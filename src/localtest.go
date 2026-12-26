package main

// 到本机测速：浏览器经网关（或本机回环）读写本服务的三个端点。
// 不开新监听端口、不写磁盘；需要自定义请求头挡住跨站触发。

import (
	"crypto/rand"
	"encoding/binary"
	"io"
	"net/http"
	"strconv"
	"time"
)

const (
	localTestHeader   = "X-FnSpeed-Local"
	localTestMaxBytes = int64(2) << 30
	localDownDefault  = int64(64) << 20
)

func localHeaderOK(r *http.Request) bool {
	return r.Header.Get(localTestHeader) == "1"
}

func (a *App) guardLocal(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method != method {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 "+method)
		return false
	}
	if !localHeaderOK(r) {
		writeErr(w, http.StatusForbidden, "缺少请求标识")
		return false
	}
	if a.EngineRunning() {
		writeErr(w, http.StatusConflict, "已有任务在运行，请先停止")
		return false
	}
	return true
}

func (a *App) handleLocalPing(w http.ResponseWriter, r *http.Request) {
	if !a.guardLocal(w, r, http.MethodGet) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleLocalDown(w http.ResponseWriter, r *http.Request) {
	if !a.guardLocal(w, r, http.MethodGet) {
		return
	}
	n := localDownDefault
	if q := r.URL.Query().Get("bytes"); q != "" {
		v, err := strconv.ParseInt(q, 10, 64)
		if err != nil || v <= 0 || v > localTestMaxBytes {
			writeErr(w, http.StatusBadRequest, "bytes 超出范围")
			return
		}
		n = v
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Encoding", "identity")
	h.Set("Content-Length", strconv.FormatInt(n, 10))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	writeRandomBody(w, r, n)
}

// writeRandomBody 用 xorshift64* 现生成不可压缩字节：压缩代理无法把速率虚高。
func writeRandomBody(w io.Writer, r *http.Request, n int64) {
	const chunk = 64 << 10
	buf := make([]byte, chunk)
	var sb [8]byte
	seed := uint64(0)
	if _, err := rand.Read(sb[:]); err == nil {
		seed = binary.LittleEndian.Uint64(sb[:])
	}
	if seed == 0 {
		seed = uint64(time.Now().UnixNano()) | 1
	}
	ctx := r.Context()
	for n > 0 {
		if ctx.Err() != nil {
			return
		}
		for i := 0; i < chunk; i += 8 {
			seed ^= seed >> 12
			seed ^= seed << 25
			seed ^= seed >> 27
			binary.LittleEndian.PutUint64(buf[i:], seed*2685821657736338717)
		}
		m := int64(chunk)
		if n < m {
			m = n
		}
		if _, err := w.Write(buf[:m]); err != nil {
			return
		}
		n -= m
	}
}

func (a *App) handleLocalUp(w http.ResponseWriter, r *http.Request) {
	if !a.guardLocal(w, r, http.MethodPost) {
		return
	}
	n, err := io.CopyBuffer(io.Discard, io.LimitReader(r.Body, localTestMaxBytes+1), make([]byte, 256<<10))
	if r.Context().Err() != nil {
		return // 前端到点中止，不写响应
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "读取请求体失败")
		return
	}
	if n > localTestMaxBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "单次上传超过上限")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bytes": n})
}
