package helps

import (
	"bytes"
	"io"
)

var claudeMessageDeltaMarker = []byte(`"message_delta"`)

type claudeFinalUsageReader struct {
	body  io.Reader
	usage *StreamUsageBuffer
	line  []byte
}

func (b *StreamUsageBuffer) ReadingClaudeFinalUsage(body io.Reader) io.Reader {
	return &claudeFinalUsageReader{body: body, usage: b}
}

func (r *claudeFinalUsageReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	rest := p[:n]
	for {
		end := bytes.IndexByte(rest, '\n')
		if end < 0 {
			break
		}
		r.observe(append(r.line, rest[:end]...))
		r.line = r.line[:0]
		rest = rest[end+1:]
	}
	r.line = append(r.line, rest...)
	return n, err
}

func (r *claudeFinalUsageReader) observe(line []byte) {
	if bytes.Contains(line, claudeMessageDeltaMarker) {
		r.usage.ObserveClaudeStream(bytes.Clone(line))
	}
}
