package llm

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strings"
)

const (
	// SSE 单行与单事件缓冲上界：防恶意/异常上游用无换行长行或海量 data 行耗尽内存。
	maxSSELineBytes  = 1 << 20 // 1 MiB
	maxSSEEventBytes = 4 << 20 // 4 MiB
)

// sseScanner reads Server-Sent Events from a response body, yielding the
// (event, data) pair of each message. Anthropic uses named events; OpenAI uses
// bare data lines. Both are handled.
type sseScanner struct {
	r *bufio.Reader
}

func newSSEScanner(body io.Reader) *sseScanner {
	return &sseScanner{r: bufio.NewReaderSize(body, 64*1024)}
}

// readLine reads one '\n'-terminated line with a hard byte cap; ReadSlice loops
// avoid the unbounded allocation of ReadString on a line with no newline.
func (s *sseScanner) readLine() (string, error) {
	var line []byte
	for {
		chunk, err := s.r.ReadSlice('\n')
		if len(line)+len(chunk) > maxSSELineBytes {
			return "", fmt.Errorf("SSE 单行超过 %d 字节上限", maxSSELineBytes)
		}
		line = append(line, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return string(line), err
		}
		return string(line), nil
	}
}

// next returns the next event's (type, data). event is "" for bare-data streams.
// Returns io.EOF at end of stream.
func (s *sseScanner) next() (event, data string, err error) {
	var buf bytes.Buffer
	for {
		line, rerr := s.readLine()
		if rerr != nil {
			if rerr == io.EOF && (buf.Len() > 0 || event != "") {
				return event, strings.TrimRight(buf.String(), "\n"), nil
			}
			return "", "", rerr
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if buf.Len() > 0 || event != "" {
				return event, strings.TrimRight(buf.String(), "\n"), nil
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(line[len("event:"):])
		case strings.HasPrefix(line, "data:"):
			d := line[len("data:"):]
			d = strings.TrimPrefix(d, " ")
			if buf.Len()+len(d)+1 > maxSSEEventBytes {
				return "", "", fmt.Errorf("SSE 事件缓冲超过 %d 字节上限", maxSSEEventBytes)
			}
			buf.WriteString(d)
			buf.WriteByte('\n')
		default:
			// comment / unknown field — ignore
		}
	}
}
