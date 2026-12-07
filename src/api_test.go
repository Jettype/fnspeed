package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 端点上限必须在「按 profileId 读回配置集」之后也成立。
// 背景：前端在端点已落盘时会省略 downloadUrls/uploadUrls，只传 profileId；
// 此时 api.go 里那条只校验显式 URL 的检查挡不住配置集里的超限端点。
func TestStartRejectsTooManyEndpointsFromProfile(t *testing.T) {
	eps := make([]Endpoint, 0, maxEndpoints+1)
	for i := 0; i <= maxEndpoints; i++ {
		eps = append(eps, Endpoint{URL: fmt.Sprintf("https://example.com/%d.bin", i), Method: "GET"})
	}
	cfg := &Config{
		Format:            ConfigFormat,
		Version:           2,
		SelectedProfileID: "cap",
		Profiles: []Profile{{
			ID: "cap", Name: "cap", Mode: "down",
			DownloadEndpoints: eps,
		}},
	}
	app := &App{cfg: cfg, settings: NewSettingsStore(t.TempDir())}

	body := `{"profileId":"cap","authorized":true,"mode":"down"}`
	req := httptest.NewRequest(http.MethodPost, "/api/start", strings.NewReader(body))
	rec := httptest.NewRecorder()
	app.handleStart(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("超限配置集应被拒绝，实际状态码 %d，响应 %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	msg, _ := out["error"].(string)
	if !strings.Contains(msg, "上限是") {
		t.Errorf("错误文案应说明上限，实际：%q", msg)
	}
}
