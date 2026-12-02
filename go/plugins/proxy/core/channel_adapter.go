package proxycore

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
)

// ChannelPrepared 渠道适配器对单次上游请求的改写与响应清理契约。
type ChannelPrepared struct {
	Body              []byte
	Headers           http.Header
	GzipBody          bool
	CleanResponseJSON func([]byte) []byte
	CleanSSEPayload   func(payload string) (cleaned string, keep bool)
	RetryOn400        func(body, errBody []byte, step int) ([]byte, bool)
}

func cloneHeader(h http.Header) http.Header {
	if h == nil {
		return nil
	}
	return h.Clone()
}

func gzipBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// sseCleanReadCloser 流式逐行清理 SSE data: 载荷（零额外块延迟，保留原行结构与注释/事件头）。
type sseCleanReadCloser struct {
	src   io.ReadCloser
	br    *bufio.Reader
	clean func(string) (string, bool)
	buf   []byte
	eof   bool
}

func newSSECleanReadCloser(src io.ReadCloser, clean func(string) (string, bool)) io.ReadCloser {
	if src == nil || clean == nil {
		return src
	}
	return &sseCleanReadCloser{
		src:   src,
		br:    bufio.NewReaderSize(src, 16*1024),
		clean: clean,
	}
}

func (r *sseCleanReadCloser) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.eof {
			return 0, io.EOF
		}
		line, err := r.br.ReadString('\n')
		if len(line) > 0 {
			r.buf = append(r.buf, r.processLine(line)...)
		}
		if err != nil {
			if err == io.EOF {
				r.eof = true
				if len(r.buf) > 0 {
					break
				}
			}
			return 0, err
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *sseCleanReadCloser) processLine(line string) string {
	trimmedRight := strings.TrimRight(line, "\r\n")
	eol := line[len(trimmedRight):]
	if !strings.HasPrefix(trimmedRight, "data:") {
		return line
	}
	payload := strings.TrimSpace(trimmedRight[5:])
	if payload == "" || payload == "[DONE]" {
		return line
	}
	cleaned, keep := r.clean(payload)
	if !keep {
		return ""
	}
	if cleaned == payload {
		return line
	}
	return "data: " + cleaned + eol
}

func (r *sseCleanReadCloser) Close() error {
	return r.src.Close()
}
