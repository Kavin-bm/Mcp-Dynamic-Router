package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"
)

// limitedTransport bounds how long a server may take to start answering the
// requests that the MCP SDK sends without the caller's context: the GET that
// opens the event stream, notifications, and the DELETE that ends a session.
// Tool calls and other JSON-RPC calls are left alone, they may take minutes.
type limitedTransport struct {
	base  http.RoundTripper
	limit time.Duration
}

func limitClient(client *http.Client, limit time.Duration) *http.Client {
	limited := http.Client{}
	if client != nil {
		limited = *client
	}
	base := limited.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	limited.Transport = limitedTransport{base: base, limit: limit}
	return &limited
}

func (t limitedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	limit := t.limit
	if request.Method == http.MethodDelete {
		limit = min(limit, closeStepTimeout)
	} else if isCall(request) {
		return t.base.RoundTrip(request)
	}
	ctx, cancel := context.WithCancel(request.Context())
	timer := time.AfterFunc(limit, cancel)
	response, err := t.base.RoundTrip(request.WithContext(ctx))
	timedOut := !timer.Stop() && request.Context().Err() == nil
	if err == nil && !timedOut {
		// The event stream stays open, so ctx must live as long as the body.
		response.Body = &cancelBody{ReadCloser: response.Body, cancel: cancel}
		return response, nil
	}
	cancel()
	if response != nil {
		_ = response.Body.Close()
	}
	if !timedOut {
		return nil, err
	}
	if request.Method == http.MethodGet && request.Header.Get("Last-Event-ID") == "" {
		// Any error here would end the session. 405 is how a server says it has
		// no event stream, and its tools work without one.
		log.Printf("[MCP Client] %s did not open an event stream within %s; continuing without tool list notifications", request.URL.Redacted(), limit)
		return &http.Response{
			Status: "405 Method Not Allowed", StatusCode: http.StatusMethodNotAllowed,
			Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: make(http.Header), Body: http.NoBody, Request: request,
		}, nil
	}
	return nil, fmt.Errorf("no answer to %s within %s", request.Method, limit)
}

// isCall reports whether request carries a JSON-RPC call, which has both an id
// and a method. Notifications have no id, responses no method.
func isCall(request *http.Request) bool {
	if request.Method != http.MethodPost {
		return false
	}
	if request.GetBody == nil {
		return true
	}
	body, err := request.GetBody()
	if err != nil {
		return true
	}
	defer body.Close()
	var message struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if err := json.NewDecoder(body).Decode(&message); err != nil {
		return true
	}
	return len(message.ID) > 0 && message.Method != ""
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}
