package helps

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

var claudeMessageDeltaMarker = []byte(`"message_delta"`)

type claudeFinalUsageReader struct {
	body      *bufio.Reader
	usage     *StreamUsageBuffer
	line      []byte
	unread    []byte
	unreadErr error
}

func (b *StreamUsageBuffer) ReadingClaudeFinalUsage(body io.Reader) io.Reader {
	return &claudeFinalUsageReader{body: bufio.NewReader(body), usage: b}
}

func (r *claudeFinalUsageReader) Read(p []byte) (int, error) {
	if len(r.unread) == 0 {
		r.readWithinOneLine()
	}
	n := copy(p, r.unread)
	r.unread = r.unread[n:]
	if len(r.unread) > 0 {
		return n, nil
	}
	return n, r.unreadErr
}

func (r *claudeFinalUsageReader) readWithinOneLine() {
	r.unread, r.unreadErr = r.body.ReadSlice('\n')
	r.line = append(r.line, r.unread...)
	if errors.Is(r.unreadErr, bufio.ErrBufferFull) {
		r.unreadErr = nil
		return
	}
	if bytes.Contains(r.line, claudeMessageDeltaMarker) {
		r.usage.ObserveClaudeStream(bytes.Clone(r.line))
	}
	r.line = r.line[:0]
}
