package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGuard(t *testing.T) {
	const local, everywhere = "127.0.0.1:8090", "0.0.0.0:8090"
	cases := []struct {
		name, listen, token, method, host string
		headers                           map[string]string
		want                              int
	}{
		{"curl or a Python agent", local, "", "POST", local, nil, 200},
		{"localhost by name", local, "", "POST", "localhost:8090", nil, 200},
		{"a page on another site", local, "", "POST", local, map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}, 403},
		{"a page on another site, GET", local, "", "GET", local, map[string]string{"Origin": "https://evil.example"}, 403},
		{"a page on another site, older browser", local, "", "POST", local, map[string]string{"Origin": "https://evil.example"}, 403},
		{"a page on another site, plain form body", local, "", "POST", local, map[string]string{"Origin": "https://evil.example", "Content-Type": "text/plain"}, 403},
		{"a sandboxed page or a local file", local, "", "POST", local, map[string]string{"Origin": "null"}, 403},
		{"another local port", local, "", "POST", local, map[string]string{"Origin": "http://localhost:3000", "Sec-Fetch-Site": "same-site"}, 403},
		{"browser extension, POST", local, "", "POST", local, map[string]string{"Origin": "chrome-extension://abcdef", "Sec-Fetch-Site": "none"}, 403},
		{"browser extension, GET", local, "", "GET", local, map[string]string{"Origin": "chrome-extension://abcdef", "Sec-Fetch-Site": "none"}, 403},
		{"an allowed page", local, "", "POST", local, map[string]string{"Origin": "https://app.example", "Sec-Fetch-Site": "cross-site"}, 200},
		{"DNS rebinding, POST", local, "", "POST", "evil.example:8090", map[string]string{"Origin": "http://evil.example:8090", "Sec-Fetch-Site": "same-origin"}, 403},
		{"DNS rebinding, GET", local, "", "GET", "evil.example:8090", nil, 403},
		{"on the network, with token", everywhere, "s3cret", "POST", "router.internal:8090", map[string]string{"Authorization": "Bearer s3cret"}, 200},
		{"on the network, token missing", everywhere, "s3cret", "POST", "router.internal:8090", nil, 401},
		{"on the network, DNS rebinding POST", everywhere, "s3cret", "POST", "evil.example:8090", map[string]string{"Authorization": "Bearer s3cret", "Origin": "http://evil.example:8090", "Sec-Fetch-Site": "same-origin"}, 403},
		{"on the network, cross-origin GET", everywhere, "s3cret", "GET", "router.internal:8090", map[string]string{"Authorization": "Bearer s3cret", "Origin": "https://evil.example"}, 403},
		{"on the network, a page on another site", everywhere, "s3cret", "POST", "router.internal:8090", map[string]string{"Authorization": "Bearer s3cret", "Origin": "https://evil.example"}, 403},
		{"token missing", local, "s3cret", "POST", local, nil, 401},
		{"token wrong", local, "s3cret", "POST", local, map[string]string{"Authorization": "Bearer nope"}, 401},
		{"token right", local, "s3cret", "POST", local, map[string]string{"Authorization": "Bearer s3cret"}, 200},
		{"token right, other host name", local, "s3cret", "POST", "host.docker.internal:8090", map[string]string{"Authorization": "Bearer s3cret"}, 200},
		{"token does not open the door to other sites", local, "s3cret", "POST", local, map[string]string{"Authorization": "Bearer s3cret", "Origin": "https://evil.example"}, 403},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			reached := false
			handler, err := guard(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }), test.listen, test.token, []string{"https://app.example"})
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(test.method, "/v1/execute", strings.NewReader("{}"))
			request.Host = test.host
			for name, value := range test.headers {
				request.Header.Set(name, value)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != test.want || reached != (test.want == 200) {
				t.Fatalf("status=%d reached=%v, want %d: %s", recorder.Code, reached, test.want, recorder.Body)
			}
		})
	}
}

func TestGuardPreflightAndHealth(t *testing.T) {
	handler, err := guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) }), "127.0.0.1:8090", "s3cret", []string{"https://app.example"})
	if err != nil {
		t.Fatal(err)
	}
	send := func(method, path, origin string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, nil)
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	if got := send("OPTIONS", "/v1/execute", "https://app.example"); got.Code != 204 || got.Header().Get("Access-Control-Allow-Origin") != "https://app.example" {
		t.Errorf("allowed preflight: %d %v", got.Code, got.Header())
	}
	if got := send("OPTIONS", "/v1/execute", "https://evil.example"); got.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("another site got permission: %v", got.Header())
	}
	if got := send("GET", "/healthz", ""); got.Code != http.StatusTeapot {
		t.Errorf("health checks need no token, got %d", got.Code)
	}
	if _, err := guard(nil, "127.0.0.1:8090", "", []string{"*"}); err == nil {
		t.Error("a wildcard origin should be refused")
	}
}

func TestGuardRequiresTokenOffLoopback(t *testing.T) {
	for _, listen := range []string{"0.0.0.0:8090", ":8090", "192.168.1.10:8090"} {
		_, err := guard(http.NewServeMux(), listen, "", nil)
		if err == nil {
			t.Errorf("guard(%q, \"\") succeeded, want error requiring ROUTERD_TOKEN", listen)
			continue
		}
		if !strings.Contains(err.Error(), "ROUTERD_TOKEN") {
			t.Errorf("guard(%q, \"\") error = %q, want mention of ROUTERD_TOKEN", listen, err.Error())
		}
	}
}
