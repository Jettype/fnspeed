package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func stunAttrBytes(typ uint16, val []byte) []byte {
	b := make([]byte, 4+len(val)+((4-len(val)%4)%4))
	binary.BigEndian.PutUint16(b[0:2], typ)
	binary.BigEndian.PutUint16(b[2:4], uint16(len(val)))
	copy(b[4:], val)
	return b
}

func addrAttrVal(ip net.IP, port int) []byte {
	v := make([]byte, 8)
	v[0] = 0
	v[1] = 0x01
	binary.BigEndian.PutUint16(v[2:4], uint16(port))
	copy(v[4:8], ip.To4())
	return v
}

func xorAddrAttrVal(ip net.IP, port int, txid [12]byte) []byte {
	v := make([]byte, 8)
	v[0] = 0
	v[1] = 0x01
	binary.BigEndian.PutUint16(v[2:4], uint16(port)^uint16(stunMagicCookie>>16))
	var key [4]byte
	binary.BigEndian.PutUint32(key[:], stunMagicCookie)
	raw := ip.To4()
	for i := 0; i < 4; i++ {
		v[4+i] = raw[i] ^ key[i]
	}
	_ = txid
	return v
}

func buildStunResp(txid [12]byte, attrs ...[]byte) []byte {
	body := bytes.Join(attrs, nil)
	b := make([]byte, 20+len(body))
	binary.BigEndian.PutUint16(b[0:2], stunBindingSuccess)
	binary.BigEndian.PutUint16(b[2:4], uint16(len(body)))
	binary.BigEndian.PutUint32(b[4:8], stunMagicCookie)
	copy(b[8:20], txid[:])
	copy(b[20:], body)
	return b
}

func TestParseStunMappedAndOther(t *testing.T) {
	var txid [12]byte
	for i := range txid {
		txid[i] = byte(i + 1)
	}
	resp := buildStunResp(txid,
		stunAttrBytes(stunAttrXorMapped, xorAddrAttrVal(net.IPv4(203, 0, 113, 9), 54321, txid)),
		stunAttrBytes(stunAttrOtherAddress, addrAttrVal(net.IPv4(198, 51, 100, 7), 3479)),
	)
	m, err := parseStun(resp)
	if err != nil {
		t.Fatal(err)
	}
	if !m.success() {
		t.Fatalf("应识别为成功响应，实际 %#x", m.typ)
	}
	mapped := mappedAddrOf(m)
	if mapped == nil || !mapped.IP.Equal(net.IPv4(203, 0, 113, 9)) || mapped.Port != 54321 {
		t.Fatalf("XOR-MAPPED-ADDRESS 解码错误: %+v", mapped)
	}
	other := otherAddrOf(m)
	if other == nil || !other.IP.Equal(net.IPv4(198, 51, 100, 7)) || other.Port != 3479 {
		t.Fatalf("OTHER-ADDRESS 解码错误: %+v", other)
	}
}

func TestParseStunPlainMappedFallback(t *testing.T) {
	var txid [12]byte
	resp := buildStunResp(txid, stunAttrBytes(stunAttrMapped, addrAttrVal(net.IPv4(192, 0, 2, 5), 1234)))
	m, err := parseStun(resp)
	if err != nil {
		t.Fatal(err)
	}
	a := mappedAddrOf(m)
	if a == nil || !a.IP.Equal(net.IPv4(192, 0, 2, 5)) || a.Port != 1234 {
		t.Fatalf("MAPPED-ADDRESS 解码错误: %+v", a)
	}
}

func TestNewBindingRequestChangeAttr(t *testing.T) {
	_, req := newBindingRequest(stunChangeIPPort)
	if len(req) != 28 {
		t.Fatalf("带 CHANGE-REQUEST 的请求应为 28 字节，实际 %d", len(req))
	}
	if binary.BigEndian.Uint16(req[20:22]) != stunAttrChangeRequest {
		t.Fatalf("属性类型错误: %#x", binary.BigEndian.Uint16(req[20:22]))
	}
	if binary.BigEndian.Uint16(req[22:24]) != 4 {
		t.Fatalf("属性长度错误: %d", binary.BigEndian.Uint16(req[22:24]))
	}
	if binary.BigEndian.Uint32(req[24:28]) != stunChangeIPPort {
		t.Fatalf("change 标志错误: %#x", binary.BigEndian.Uint32(req[24:28]))
	}
	_, plain := newBindingRequest(0)
	if len(plain) != 20 {
		t.Fatalf("普通 Binding 应为 20 字节，实际 %d", len(plain))
	}
}

func TestClassifyNAT(t *testing.T) {
	cases := []struct {
		nat       bool
		mapping   string
		filtering string
		want      string
	}{
		{false, "", "", "none"},
		{true, "endpoint_independent", "endpoint_independent", "full"},
		{true, "endpoint_independent", "address_dependent", "restricted"},
		{true, "endpoint_independent", "address_port_dependent", "port_restricted"},
		{true, "endpoint_independent", "unknown", "cone"},
		{true, "address_dependent", "unknown", "symmetric"},
		{true, "address_port_dependent", "unknown", "symmetric"},
		{true, "unknown", "unknown", "unknown"},
	}
	for _, c := range cases {
		if got := classifyNAT(c.nat, c.mapping, c.filtering); got != c.want {
			t.Errorf("classifyNAT(%v,%q,%q)=%q，期望 %q", c.nat, c.mapping, c.filtering, got, c.want)
		}
	}
}

func TestBuiltinSTUNServers(t *testing.T) {
	if len(stunServerOptions) < 2 {
		t.Fatal("内置 STUN 列表不应为空")
	}
	if len(defaultSTUNServers) != len(stunServerOptions) {
		t.Fatalf("默认探测列表应与内置选项一致: %d vs %d", len(defaultSTUNServers), len(stunServerOptions))
	}
	seen := map[string]bool{}
	for _, o := range stunServerOptions {
		if o.Value == "" || o.Label == "" {
			t.Fatalf("选项缺少值或名称: %+v", o)
		}
		if seen[o.Value] {
			t.Fatalf("重复的 STUN 服务器: %q", o.Value)
		}
		seen[o.Value] = true
		if !isBuiltinSTUNServer(o.Value) {
			t.Fatalf("%q 应被识别为内置服务器", o.Value)
		}
		if _, err := resolveSTUNServer(o.Value); err != nil {
			t.Fatalf("%q 解析失败: %v", o.Value, err)
		}
	}
	for _, bad := range []string{"", "127.0.0.1:3478", "stun.example.com:3478", "https://stun.miwifi.com:3478"} {
		if isBuiltinSTUNServer(bad) {
			t.Fatalf("%q 不应在内置名单里", bad)
		}
	}
}

func TestHandleNATValidation(t *testing.T) {
	a := &App{stats: NewStats()}

	rec := httptest.NewRecorder()
	a.handleNAT(rec, httptest.NewRequest(http.MethodGet, "/api/nat", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET 应返回内置服务器列表，实际 %d", rec.Code)
	}
	var list struct {
		Servers []stunServerOption `json:"servers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Servers) != len(stunServerOptions) || list.Servers[0].Value == "" {
		t.Fatalf("GET 列表异常: %+v", list.Servers)
	}

	rec = httptest.NewRecorder()
	a.handleNAT(rec, httptest.NewRequest(http.MethodPut, "/api/nat", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT 应 405，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/nat", strings.NewReader(`{"server":"127.0.0.1:3478"}`))
	a.handleNAT(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非内置服务器应 400，实际 %d", rec.Code)
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["error"] == nil {
		t.Fatal("400 响应应带 error")
	}
}

func TestUsableOther(t *testing.T) {
	primary := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 1), Port: 3478}
	if usableOther(primary, &net.UDPAddr{IP: net.IPv4(203, 0, 113, 1), Port: 3479}) {
		t.Fatal("同 IP 的备用地址不能用于换 IP 过滤判定")
	}
	if !usableOther(primary, &net.UDPAddr{IP: net.IPv4(203, 0, 113, 2), Port: 3479}) {
		t.Fatal("不同 IP 的备用地址应可用")
	}
	if usableOther(primary, nil) {
		t.Fatal("nil 备用地址不可用")
	}
}
