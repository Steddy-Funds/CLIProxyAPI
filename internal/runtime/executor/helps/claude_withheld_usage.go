package helps

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

var (
	claudeMessageDeltaMarker = []byte(`"message_delta"`)
	claudeEventDataPrefix    = []byte("data:")
)

type claudeFinalUsageReader struct {
	body      *bufio.Reader
	usage     *StreamUsageBuffer
	line      []byte
	eventData []byte
	inDelta   bool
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
	r.observeLine()
	r.line = r.line[:0]
}

func (r *claudeFinalUsageReader) observeLine() {
	content := bytes.TrimSpace(r.line)
	if len(content) == 0 {
		r.eventData = r.eventData[:0]
		r.inDelta = false
		return
	}
	if bytes.Contains(content, claudeMessageDeltaMarker) {
		r.inDelta = true
		r.usage.ObserveClaudeStream(bytes.Clone(content))
	}
	if !bytes.HasPrefix(content, claudeEventDataPrefix) {
		return
	}
	r.eventData = append(append(r.eventData, content...), '\n')
	if r.inDelta {
		r.usage.ObserveClaudeSSEEvent(bytes.Clone(r.eventData))
	}
}
