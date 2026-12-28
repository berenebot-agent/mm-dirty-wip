package mailparse

import (
	"bytes"
	"io"
	"net/textproto"
	"strings"
)

// maxScanPart bounds how much of one decoded part VisitContent reads, matching
// the body limit parsing applies.
const maxScanPart = 10 << 20

// VisitContent calls visit with the decoded subject and the decoded bytes of
// every part of a message, descending into attached messages, so a caller can
// search what a reader could see whatever transfer encoding carries it. A
// damaged message is visited as far as it can be read.
//
// complete reports whether the whole message was reachable within the limits.
// It is false when the header block could not be read or the walk stopped at a
// depth, part or read bound, so a caller protecting a secret can fail safe
// instead of treating an unread part as absent.
func VisitContent(raw []byte, visit func([]byte), limits ...Limits) (complete bool) {
	lim := resolveLimits(limits)
	lim.damaged = true
	return visitContent(raw, visit, lim, lim.depth())
}

func visitContent(raw []byte, visit func([]byte), lim Limits, depth int) (complete bool) {
	if depth <= 0 {
		return false
	}
	msg, err := readMessage(bytes.NewReader(raw), lim)
	if err != nil {
		return false
	}
	visit([]byte(decodeHeader(msg.Header.Get("Subject"))))
	complete = true
	// A read error inside walkMIME ends the walk; the visit callback itself
	// always returns nil so the walk's own error is the completeness signal.
	if walkMIME(textproto.MIMEHeader(msg.Header), msg.Body, func(info partInfo, r io.Reader) error {
		// A read error keeps what was decoded before it.
		body, _ := io.ReadAll(io.LimitReader(decodeTransfer(info.Transfer, r), maxScanPart))
		visit(convertCharset(body, info.Params["charset"]))
		if strings.HasPrefix(strings.ToLower(info.Media), "message/") && !visitContent(body, visit, lim, depth-1) {
			complete = false
		}
		return nil
	}, lim) != nil {
		return false
	}
	return complete
}
