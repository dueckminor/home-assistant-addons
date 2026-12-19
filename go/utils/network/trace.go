//go:build !release

package network

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

// This file is only compiled into debug builds (build tag "release" not set).

// traceMaxBody limits how much of a single request/response body is kept in
// memory and written to the trace file (per direction and exchange).
const traceMaxBody = 8 << 20

var traceFileMutex sync.Mutex

// newTraceMiddleware returns a gin middleware which writes a complete trace
// (all headers and all body data) of every request/response pair to the
// file 'filename'. The file is appended to and created with mode 0600, as
// it contains credentials, cookies and other sensitive data.
func newTraceMiddleware(filename string) gin.HandlerFunc {
	if filename == "" {
		return nil
	}
	fmt.Printf("TRACE enabled: writing to %s\n", filename)

	return func(c *gin.Context) {
		start := time.Now()
		reqBody := &traceBuffer{}
		if c.Request.Body != nil && c.Request.Body != http.NoBody {
			c.Request.Body = &traceReadCloser{ReadCloser: c.Request.Body, buf: reqBody}
		}
		respBody := &traceBuffer{}
		c.Writer = &traceResponseWriter{ResponseWriter: c.Writer, buf: respBody}

		defer func() {
			// Written in a defer, so the exchange is also traced if a
			// handler panics or the client disconnects mid-way.
			var out bytes.Buffer
			fmt.Fprintf(&out, "=== %s  client=%s ===\n", start.Format(time.RFC3339Nano), c.Request.RemoteAddr)
			fmt.Fprintf(&out, ">>> REQUEST\n%s %s %s\nHost: %s\n", c.Request.Method, c.Request.RequestURI, c.Request.Proto, c.Request.Host)
			writeTraceHeaders(&out, c.Request.Header)
			writeTraceBody(&out, reqBody, c.Request.Header.Get("Content-Encoding"))
			fmt.Fprintf(&out, "<<< RESPONSE\n%d %s\n", c.Writer.Status(), http.StatusText(c.Writer.Status()))
			writeTraceHeaders(&out, c.Writer.Header())
			writeTraceBody(&out, respBody, c.Writer.Header().Get("Content-Encoding"))
			fmt.Fprintf(&out, "=== end (duration %s) ===\n\n", time.Since(start))
			appendTraceFile(filename, out.Bytes())
		}()

		c.Next()
	}
}

func appendTraceFile(filename string, data []byte) {
	traceFileMutex.Lock()
	defer traceFileMutex.Unlock()

	if err := os.MkdirAll(filepath.Dir(filename), 0o700); err != nil {
		fmt.Printf("TRACE: cannot create directory for %s: %v\n", filename, err)
		return
	}
	f, err := os.OpenFile(filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Printf("TRACE: cannot open %s: %v\n", filename, err)
		return
	}
	defer f.Close()
	if _, err = f.Write(data); err != nil {
		fmt.Printf("TRACE: cannot write %s: %v\n", filename, err)
	}
}

func writeTraceHeaders(out *bytes.Buffer, header http.Header) {
	names := make([]string, 0, len(header))
	for name := range header {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, value := range header[name] {
			fmt.Fprintf(out, "%s: %s\n", name, value)
		}
	}
}

func writeTraceBody(out *bytes.Buffer, buf *traceBuffer, contentEncoding string) {
	data := buf.data
	if len(data) == 0 {
		out.WriteString("\n[no body]\n")
		return
	}
	note := ""
	if contentEncoding == "gzip" && !buf.truncated {
		if zr, err := gzip.NewReader(bytes.NewReader(data)); err == nil {
			if decoded, err := io.ReadAll(zr); err == nil {
				data = decoded
				note = ", decoded from gzip"
			}
		}
	}
	fmt.Fprintf(out, "\n[body: %d bytes%s", len(data), note)
	if buf.truncated {
		fmt.Fprintf(out, ", TRUNCATED at %d bytes (%d bytes not captured)", traceMaxBody, buf.dropped)
	}
	out.WriteString("]\n")
	if utf8.Valid(data) {
		out.Write(data)
		out.WriteString("\n")
	} else {
		out.WriteString(hex.Dump(data))
	}
}

// traceBuffer collects up to traceMaxBody bytes.
type traceBuffer struct {
	data      []byte
	truncated bool
	dropped   int64
}

func (b *traceBuffer) Write(p []byte) {
	free := traceMaxBody - len(b.data)
	if free >= len(p) {
		b.data = append(b.data, p...)
		return
	}
	if free > 0 {
		b.data = append(b.data, p[:free]...)
	}
	b.truncated = true
	b.dropped += int64(len(p) - max(free, 0))
}

type traceReadCloser struct {
	io.ReadCloser
	buf *traceBuffer
}

func (t *traceReadCloser) Read(p []byte) (n int, err error) {
	n, err = t.ReadCloser.Read(p)
	if n > 0 {
		t.buf.Write(p[:n])
	}
	return n, err
}

type traceResponseWriter struct {
	gin.ResponseWriter
	buf *traceBuffer
}

func (w *traceResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.buf.Write(p[:n])
	}
	return n, err
}

func (w *traceResponseWriter) WriteString(s string) (int, error) {
	n, err := w.ResponseWriter.WriteString(s)
	if n > 0 {
		w.buf.Write([]byte(s[:n]))
	}
	return n, err
}
