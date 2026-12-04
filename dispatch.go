package goapitomcp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
)

// Only MCP dispatch captures a bounded response. Normal HTTP handlers retain
// their standard http.ResponseWriter contract.
type upstreamDispatch func(*mcpResponse, *http.Request)

func newUpstreamDispatch(cfg Config) upstreamDispatch {
	if cfg.APIHandler != nil {
		handler := MCPValidationMiddleware(cfg.APIHandler)
		return func(w *mcpResponse, r *http.Request) {
			r.RequestURI = r.URL.RequestURI()
			if r.Body == nil {
				r.Body = http.NoBody
			}
			defer r.Body.Close()
			handler.ServeHTTP(w, r)
		}
	}
	client := cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	return func(w *mcpResponse, r *http.Request) {
		runMCPValidationMiddleware(r, func(req *http.Request) { dispatchHTTP(client, w, req) })
	}
}

func dispatchHTTP(client *http.Client, w *mcpResponse, r *http.Request) {
	resp, err := client.Do(r)
	if err != nil {
		w.err = err
		return
	}
	defer resp.Body.Close()
	w.header = resp.Header
	w.WriteHeader(resp.StatusCode)
	// Stop reading as soon as the response exceeds this tool's budget.
	var body io.Reader = resp.Body
	if w.limit < math.MaxInt64 {
		body = io.LimitReader(body, w.limit+1)
	}
	_, err = io.Copy(w, body)
	if err != nil {
		w.err = err
	}
}

type mcpResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
	limit  int64
	err    error
}

func newMCPResponse(limit int64) *mcpResponse {
	return &mcpResponse{header: make(http.Header), limit: limit}
}

func (w *mcpResponse) statusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func (w *mcpResponse) Header() http.Header { return w.header }

func (w *mcpResponse) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
}

func (w *mcpResponse) Write(data []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if w.status == 0 && len(data) > 0 && w.header.Get("Content-Type") == "" {
		w.header.Set("Content-Type", http.DetectContentType(data))
	}
	w.WriteHeader(http.StatusOK)
	if int64(len(data)) > w.limit-int64(w.body.Len()) {
		w.err = fmt.Errorf("response body exceeds %d byte limit", w.limit)
		if w.limit == maxResponseBytes {
			w.err = errors.New("response body exceeds 10 MiB limit")
		}
		return 0, w.err
	}
	return w.body.Write(data)
}
