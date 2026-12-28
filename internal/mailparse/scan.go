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
func VisitContent(raw []byte, visit func([]byte), limits ...Limits) {
	lim := resolveLimits(limits)
	lim.damaged = true
	visitContent(raw, visit, lim, lim.depth())
}

func visitContent(raw []byte, visit func([]byte), lim Limits, depth int) {
	if depth <= 0 {
		return
	}
	msg, err := readMessage(bytes.NewReader(raw), lim)
	if err != nil {
		return
	}
	visit([]byte(decodeHeader(msg.Header.Get("Subject"))))
	_ = walkMIME(textproto.MIMEHeader(msg.Header), msg.Body, func(info partInfo, r io.Reader) error {
		// A read error keeps what was decoded before it.
		body, _ := io.ReadAll(io.LimitReader(decodeTransfer(info.Transfer, r), maxScanPart))
		visit(convertCharset(body, info.Params["charset"]))
		if strings.HasPrefix(strings.ToLower(info.Media), "message/") {
			visitContent(body, visit, lim, depth-1)
		}
		return nil
	}, lim)
}
