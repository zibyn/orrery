package api

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// captureConn records what relayHTTP writes and answers with a canned response.
type captureConn struct {
	response *bytes.Reader
	written  bytes.Buffer
}

func (c *captureConn) Read(p []byte) (int, error)       { return c.response.Read(p) }
func (c *captureConn) Write(p []byte) (int, error)      { return c.written.Write(p) }
func (c *captureConn) Close() error                     { return nil }
func (c *captureConn) LocalAddr() net.Addr              { return nil }
func (c *captureConn) RemoteAddr() net.Addr             { return nil }
func (c *captureConn) SetDeadline(time.Time) error      { return nil }
func (c *captureConn) SetReadDeadline(time.Time) error  { return nil }
func (c *captureConn) SetWriteDeadline(time.Time) error { return nil }

// A downloaded Sandbox file is written by code in the Sandbox; served on the
// console origin, it must download rather than render, whatever its type.
func TestSandboxFileDownloadNeverRenders(t *testing.T) {
	body := "<script>alert(1)</script>"
	conn := &captureConn{response: bytes.NewReader([]byte(
		"HTTP/1.1 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nContent-Length: 25\r\n\r\n" + body))}
	req := httptest.NewRequest(http.MethodGet, "https://cp.example.test/api/v1/sandboxes/x/files/content?path=report.html", nil)
	rec := httptest.NewRecorder()

	proxyFile(rec, req, conn, "/content")

	h := rec.Result().Header
	if h.Get("Content-Disposition") != "attachment" || h.Get("X-Content-Type-Options") != "nosniff" ||
		h.Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("download headers = %v, want attachment, nosniff and a sandbox CSP", h)
	}
	if h.Get("Content-Type") != "text/html; charset=utf-8" || rec.Body.String() != body {
		t.Fatalf("download = %q %q, want the Agent's type and body unchanged", h.Get("Content-Type"), rec.Body)
	}
}

// A proxy in front of the Control Plane (nginx's connection_upgrade map) sends
// Connection: close for ordinary requests. Forwarding that flag down the
// tunnel makes the Agent close the tunnel as soon as it writes the response,
// racing the Control Plane's read and surfacing as a 503.
func TestRelayHTTPDropsConnectionClose(t *testing.T) {
	conn := &captureConn{response: bytes.NewReader([]byte(
		"HTTP/1.1 204 No Content\r\nContent-Length: 0\r\n\r\n"))}
	req := httptest.NewRequest(http.MethodGet, "https://cp.example.test/sandboxes/x/files?path=.", nil)
	req.RequestURI = ""
	req.Close = true
	req.Header.Set("Connection", "close")

	relayHTTP(httptest.NewRecorder(), conn, req, "unavailable")

	if bytes.Contains(conn.written.Bytes(), []byte("Connection: close")) {
		t.Fatalf("relay forwarded Connection: close:\n%s", conn.written.String())
	}
}
