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
// complete reports whether the whole message was reached and decoded within
// the limits. The walk is strict: unlike inbound storage, a tolerated multipart
// traversal error (a malformed part header, for instance) stops the scan instead
// of skipping the rest, so complete is false when the header block could not be
// read, the walk stopped at a depth, part or traversal error, a part was larger
// than the scan bound, or a read or transfer decode failed before the part
// ended. A caller protecting a secret therefore fails safe instead of treating
// an unread part as absent.
func VisitContent(raw []byte, visit func([]byte), limits ...Limits) (complete bool) {
	lim := resolveLimits(limits)
	lim.damaged = false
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
	// The visit callback always returns nil so the walk itself reports whether
	// it reached every part; a part that could not be read in full is recorded
	// here.
	if walkMIME(textproto.MIMEHeader(msg.Header), msg.Body, func(info partInfo, r io.Reader) error {
		// Whatever was decoded before a failure is still visited.
		body, err := io.ReadAll(io.LimitReader(decodeTransfer(info.Transfer, r), maxScanPart+1))
		if err != nil || len(body) > maxScanPart {
			complete = false
		}
		if len(body) > maxScanPart {
			body = body[:maxScanPart]
		}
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
