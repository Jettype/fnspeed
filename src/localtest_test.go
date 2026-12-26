package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLocalEndpointsRequireHeaderAndMethod(t *testing.T) {
	a := &App{stats: NewStats()}

	rec := httptest.NewRecorder()
	a.handleLocalPing(rec, httptest.NewRequest(http.MethodGet, "/api/local/ping", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("缺少请求头应 403，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/local/down", nil)
	req.Header.Set(localTestHeader, "1")
	a.handleLocalDown(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST 下载端点应 405，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/local/ping", nil)
	req.Header.Set(localTestHeader, "1")
	a.handleLocalPing(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("正常 ping 应 204，实际 %d", rec.Code)
	}
}

func TestLocalEndpointsBlockedWhileEngineRunning(t *testing.T) {
	a := &App{stats: NewStats()}
	a.engine = &Engine{}
	defer func() { a.engine = nil }()

	for _, tc := range []struct {
		name string
		fn   func(w http.ResponseWriter, r *http.Request)
		req  *http.Request
	}{
		{"ping", a.handleLocalPing, httptest.NewRequest(http.MethodGet, "/api/local/ping", nil)},
		{"down", a.handleLocalDown, httptest.NewRequest(http.MethodGet, "/api/local/down?bytes=10", nil)},
		{"up", a.handleLocalUp, httptest.NewRequest(http.MethodPost, "/api/local/up", bytes.NewReader([]byte("x")))},
	} {
		tc.req.Header.Set(localTestHeader, "1")
		rec := httptest.NewRecorder()
		tc.fn(rec, tc.req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s：引擎运行中应 409，实际 %d", tc.name, rec.Code)
		}
	}
}

func TestLocalDownStreamsRequestedBytes(t *testing.T) {
	a := &App{stats: NewStats()}
	get := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/local/down?bytes=1000", nil)
		req.Header.Set(localTestHeader, "1")
		rec := httptest.NewRecorder()
		a.handleLocalDown(rec, req)
		return rec
	}
	rec := get()
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	if rec.Body.Len() != 1000 {
		t.Fatalf("应输出 1000 字节，实际 %d", rec.Body.Len())
	}
	if cl := rec.Header().Get("Content-Length"); cl != "1000" {
		t.Fatalf("Content-Length 应为 1000，实际 %q", cl)
	}
	if rec.Body.Bytes() == nil || bytes.Equal(rec.Body.Bytes(), get().Body.Bytes()) {
		t.Fatal("两次响应内容不应相同（需不可压缩、带随机性）")
	}

	bad := []string{"bytes=0", "bytes=-1", "bytes=2147483649", "bytes=abc"}
	for _, q := range bad {
		req := httptest.NewRequest(http.MethodGet, "/api/local/down?"+q, nil)
		req.Header.Set(localTestHeader, "1")
		rec := httptest.NewRecorder()
		a.handleLocalDown(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s 应 400，实际 %d", q, rec.Code)
		}
	}
}

func TestLocalUpDiscardsAndCounts(t *testing.T) {
	a := &App{stats: NewStats()}
	body := bytes.Repeat([]byte{'a'}, 4096)
	req := httptest.NewRequest(http.MethodPost, "/api/local/up", bytes.NewReader(body))
	req.Header.Set(localTestHeader, "1")
	rec := httptest.NewRecorder()
	a.handleLocalUp(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	var out struct {
		Bytes int64 `json:"bytes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Bytes != int64(len(body)) {
		t.Fatalf("应计数 %d，实际 %d", len(body), out.Bytes)
	}
}
