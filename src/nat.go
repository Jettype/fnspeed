package main

// NAT 检测：只发 UDP STUN Binding（RFC 5389 / RFC 5780），不监听端口、不需要 root。
// 分类口径：
//
//	映射行为：同一本地端口向主服务器与备用地址发 Binding，比较映射是否一致
//	过滤行为：CHANGE-REQUEST 要求服务器换 IP / 端口回包，看能否收到
//
// 公共 STUN 多数不支持 CHANGE-REQUEST；拿不到过滤行为时只报 cone / unknown，不硬猜。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	stunMagicCookie    = 0x2112A442
	stunBindingRequest = 0x0001
	stunBindingSuccess = 0x0101

	stunAttrMapped         = 0x0001
	stunAttrChangeRequest  = 0x0003
	stunAttrChangedAddress = 0x0005
	stunAttrXorMapped      = 0x0020
	stunAttrOtherAddress   = 0x802C

	stunChangePort   = 0x02
	stunChangeIPPort = 0x06

	natProbeTimeout  = 2 * time.Second
	natDetectTimeout = 16 * time.Second
)

// stunServerOptions 是内置的常用公开 STUN 服务器：前端直接下拉选择，后端只接受这份名单。
// 前三个带 OTHER-ADDRESS（可判定过滤行为），其余用于映射比对与兜底。
type stunServerOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

var stunServerOptions = []stunServerOption{
	{Value: "stun.miwifi.com:3478", Label: "小米 · stun.miwifi.com:3478"},
	{Value: "stun.nextcloud.com:443", Label: "Nextcloud · stun.nextcloud.com:443"},
	{Value: "stun.hot-chilli.net:3478", Label: "Hot-Chilli · stun.hot-chilli.net:3478"},
	{Value: "stun.cloudflare.com:3478", Label: "Cloudflare · stun.cloudflare.com:3478"},
	{Value: "stun.l.google.com:19302", Label: "Google · stun.l.google.com:19302"},
	{Value: "stun.chat.bilibili.com:3478", Label: "哔哩哔哩 · stun.chat.bilibili.com:3478"},
}

var defaultSTUNServers = func() []string {
	out := make([]string, 0, len(stunServerOptions))
	for _, o := range stunServerOptions {
		out = append(out, o.Value)
	}
	return out
}()

func isBuiltinSTUNServer(s string) bool {
	for _, o := range stunServerOptions {
		if o.Value == s {
			return true
		}
	}
	return false
}

var errStunTimeout = errors.New("stun timeout")

type NATResult struct {
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
	NAT        bool   `json:"nat"`
	Type       string `json:"type,omitempty"`
	Mapping    string `json:"mapping,omitempty"`
	Filtering  string `json:"filtering,omitempty"`
	MappedIP   string `json:"mappedIp,omitempty"`
	MappedPort int    `json:"mappedPort,omitempty"`
	LocalIP    string `json:"localIp,omitempty"`
	LocalPort  int    `json:"localPort,omitempty"`
	Server     string `json:"server,omitempty"`
}

type stunMsg struct {
	typ   uint16
	txid  [12]byte
	attrs map[uint16][]byte
}

func (m *stunMsg) success() bool { return m != nil && m.typ == stunBindingSuccess }

func newBindingRequest(change uint32) ([12]byte, []byte) {
	var txid [12]byte
	_, _ = rand.Read(txid[:])
	body := 0
	if change != 0 {
		body = 8
	}
	b := make([]byte, 20+body)
	binary.BigEndian.PutUint16(b[0:2], stunBindingRequest)
	binary.BigEndian.PutUint16(b[2:4], uint16(body))
	binary.BigEndian.PutUint32(b[4:8], stunMagicCookie)
	copy(b[8:20], txid[:])
	if change != 0 {
		binary.BigEndian.PutUint16(b[20:22], stunAttrChangeRequest)
		binary.BigEndian.PutUint16(b[22:24], 4)
		binary.BigEndian.PutUint32(b[24:28], change)
	}
	return txid, b
}

func parseStun(b []byte) (*stunMsg, error) {
	if len(b) < 20 {
		return nil, errors.New("stun packet too short")
	}
	if binary.BigEndian.Uint32(b[4:8]) != stunMagicCookie {
		return nil, errors.New("stun bad cookie")
	}
	m := &stunMsg{typ: binary.BigEndian.Uint16(b[0:2]), attrs: make(map[uint16][]byte, 8)}
	copy(m.txid[:], b[8:20])
	n := int(binary.BigEndian.Uint16(b[2:4]))
	end := 20 + n
	if end > len(b) {
		end = len(b)
	}
	off := 20
	for off+4 <= end {
		at := binary.BigEndian.Uint16(b[off : off+2])
		al := int(binary.BigEndian.Uint16(b[off+2 : off+4]))
		off += 4
		if off+al > end {
			break
		}
		if _, dup := m.attrs[at]; !dup {
			m.attrs[at] = append([]byte(nil), b[off:off+al]...)
		}
		off += al
		if pad := (4 - al%4) % 4; pad > 0 {
			off += pad
		}
	}
	return m, nil
}

func decodeStunAddr(v []byte, xor bool, txid [12]byte) *net.UDPAddr {
	if len(v) < 8 {
		return nil
	}
	port := int(binary.BigEndian.Uint16(v[2:4]))
	if xor {
		port ^= int(stunMagicCookie >> 16)
	}
	var raw []byte
	switch v[1] {
	case 0x01:
		raw = append([]byte(nil), v[4:8]...)
		if xor {
			var key [4]byte
			binary.BigEndian.PutUint32(key[:], stunMagicCookie)
			for i := 0; i < 4; i++ {
				raw[i] ^= key[i]
			}
		}
		return &net.UDPAddr{IP: net.IPv4(raw[0], raw[1], raw[2], raw[3]), Port: port}
	case 0x02:
		if len(v) < 20 {
			return nil
		}
		raw = append([]byte(nil), v[4:20]...)
		if xor {
			var key [16]byte
			binary.BigEndian.PutUint32(key[0:4], stunMagicCookie)
			copy(key[4:], txid[:])
			for i := 0; i < 16; i++ {
				raw[i] ^= key[i]
			}
		}
		return &net.UDPAddr{IP: net.IP(raw), Port: port}
	default:
		return nil
	}
}

func mappedAddrOf(m *stunMsg) *net.UDPAddr {
	if m == nil {
		return nil
	}
	if v := m.attrs[stunAttrXorMapped]; v != nil {
		if a := decodeStunAddr(v, true, m.txid); a != nil {
			return a
		}
	}
	if v := m.attrs[stunAttrMapped]; v != nil {
		return decodeStunAddr(v, false, m.txid)
	}
	return nil
}

func otherAddrOf(m *stunMsg) *net.UDPAddr {
	if m == nil {
		return nil
	}
	if v := m.attrs[stunAttrOtherAddress]; v != nil {
		if a := decodeStunAddr(v, false, m.txid); a != nil {
			return a
		}
	}
	if v := m.attrs[stunAttrChangedAddress]; v != nil {
		return decodeStunAddr(v, false, m.txid)
	}
	return nil
}

func sameUDPAddr(a, b *net.UDPAddr) bool {
	if a == nil || b == nil || a.IP == nil || b.IP == nil {
		return false
	}
	return a.Port == b.Port && a.IP.Equal(b.IP)
}

// usableOther：备用地址必须是另一个 IP（换 IP 的过滤测试依赖它）；
// 只有一个 IP 的服务器无法承载过滤判定。
func usableOther(primary, other *net.UDPAddr) bool {
	if primary == nil || other == nil || other.Port <= 0 || other.IP == nil {
		return false
	}
	return !other.IP.Equal(primary.IP)
}

func resolveSTUNServer(s string) (*net.UDPAddr, error) {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(s))
	if err != nil || strings.TrimSpace(host) == "" {
		return nil, errors.New("STUN 服务器格式应为 host:port")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("STUN 服务器端口无效")
	}
	addr, err := net.ResolveUDPAddr("udp4", net.JoinHostPort(host, portStr))
	if err != nil || addr.IP == nil || addr.IP.To4() == nil {
		return nil, errors.New("STUN 服务器无法解析")
	}
	return addr, nil
}

type stunCandidate struct {
	server string
	addr   *net.UDPAddr
	other  *net.UDPAddr
	rtt    time.Duration
}

func quickProbe(ctx context.Context, server string, timeout time.Duration) (stunCandidate, bool) {
	raddr, err := resolveSTUNServer(server)
	if err != nil {
		return stunCandidate{}, false
	}
	conn, err := net.DialUDP("udp4", nil, raddr)
	if err != nil {
		return stunCandidate{}, false
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl); d < timeout {
			timeout = d
		}
	}
	if timeout <= 0 {
		return stunCandidate{}, false
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	txid, req := newBindingRequest(0)
	t0 := time.Now()
	if _, err := conn.Write(req); err != nil {
		return stunCandidate{}, false
	}
	buf := make([]byte, 1500)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return stunCandidate{}, false
		}
		m, err := parseStun(buf[:n])
		if err != nil || m.txid != txid || !m.success() {
			continue
		}
		if mappedAddrOf(m) == nil {
			return stunCandidate{}, false
		}
		other := otherAddrOf(m)
		if !usableOther(raddr, other) {
			other = nil
		}
		return stunCandidate{server: server, addr: raddr, other: other, rtt: time.Since(t0)}, true
	}
}

func probeServers(ctx context.Context, servers []string, timeout time.Duration) []stunCandidate {
	seen := make(map[string]bool, len(servers))
	var list []string
	for _, s := range servers {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		list = append(list, s)
	}
	out := make(chan stunCandidate, len(list))
	var wg sync.WaitGroup
	for _, s := range list {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			defer guard("stun-probe")
			if c, ok := quickProbe(ctx, s, timeout); ok {
				out <- c
			}
		}(s)
	}
	wg.Wait()
	close(out)
	var cs []stunCandidate
	for c := range out {
		cs = append(cs, c)
	}
	sort.SliceStable(cs, func(i, j int) bool {
		hi := usableOther(cs[i].addr, cs[i].other)
		hj := usableOther(cs[j].addr, cs[j].other)
		if hi != hj {
			return hi
		}
		return cs[i].rtt < cs[j].rtt
	})
	return cs
}

func exchange(conn *net.UDPConn, ctx context.Context, dst *net.UDPAddr, change uint32, timeout time.Duration) (*stunMsg, *net.UDPAddr, error) {
	txid, req := newBindingRequest(change)
	deadline := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if !deadline.After(time.Now()) {
		return nil, nil, context.DeadlineExceeded
	}
	_ = conn.SetDeadline(deadline)
	if _, err := conn.WriteToUDP(req, dst); err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, err
	}
	buf := make([]byte, 1500)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				return nil, nil, errStunTimeout
			}
			return nil, nil, err
		}
		m, perr := parseStun(buf[:n])
		if perr != nil || m.txid != txid {
			continue
		}
		return m, from, nil
	}
}

func localIPFor(remote *net.UDPAddr) (net.IP, error) {
	c, err := net.DialUDP("udp4", nil, remote)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	la, ok := c.LocalAddr().(*net.UDPAddr)
	if !ok || la.IP == nil {
		return nil, errors.New("无法确定本机地址")
	}
	return la.IP, nil
}

func classifyNAT(nat bool, mapping, filtering string) string {
	if !nat {
		return "none"
	}
	switch mapping {
	case "endpoint_independent":
		switch filtering {
		case "endpoint_independent":
			return "full"
		case "address_dependent":
			return "restricted"
		case "address_port_dependent":
			return "port_restricted"
		default:
			return "cone"
		}
	case "", "unknown":
		return "unknown"
	default:
		return "symmetric"
	}
}

func detectOne(ctx context.Context, cand stunCandidate, alts []stunCandidate, timeout time.Duration) NATResult {
	res := NATResult{Server: cand.server}
	localIP, err := localIPFor(cand.addr)
	if err != nil {
		res.Error = "无法确定本机出口地址"
		return res
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: localIP, Port: 0})
	if err != nil {
		res.Error = "创建 UDP 套接字失败"
		return res
	}
	defer conn.Close()
	local := conn.LocalAddr().(*net.UDPAddr)
	res.LocalIP, res.LocalPort = local.IP.String(), local.Port

	m1, from1, err := exchange(conn, ctx, cand.addr, 0, timeout)
	if err != nil || !sameUDPAddr(from1, cand.addr) || !m1.success() {
		res.Error = "STUN 服务器无响应"
		return res
	}
	mapped := mappedAddrOf(m1)
	if mapped == nil {
		res.Error = "STUN 响应缺少映射地址"
		return res
	}
	res.OK = true
	res.MappedIP, res.MappedPort = mapped.IP.String(), mapped.Port
	if mapped.IP.Equal(local.IP) && mapped.Port == local.Port {
		res.NAT = false
		res.Type = "none"
		return res
	}
	res.NAT = true

	other := cand.other
	if !usableOther(cand.addr, other) {
		other = otherAddrOf(m1)
		if !usableOther(cand.addr, other) {
			other = nil
		}
	}

	mapping := "unknown"
	if other != nil {
		// RFC 5780 映射测试：换 IP 同端口 → 换 IP 换端口
		dst := &net.UDPAddr{IP: other.IP, Port: cand.addr.Port}
		m2, from2, e2 := exchange(conn, ctx, dst, 0, timeout)
		if e2 == nil && sameUDPAddr(from2, dst) && m2.success() {
			a2 := mappedAddrOf(m2)
			if a2 != nil {
				if sameUDPAddr(a2, mapped) {
					mapping = "endpoint_independent"
				} else {
					m3, from3, e3 := exchange(conn, ctx, other, 0, timeout)
					if e3 == nil && sameUDPAddr(from3, other) && m3.success() {
						if a3 := mappedAddrOf(m3); a3 != nil {
							if sameUDPAddr(a3, a2) {
								mapping = "address_dependent"
							} else {
								mapping = "address_port_dependent"
							}
						}
					} else {
						mapping = "address_dependent"
					}
				}
			}
		} else {
			m2, from2, e2 = exchange(conn, ctx, other, 0, timeout)
			if e2 == nil && sameUDPAddr(from2, other) && m2.success() {
				if a2 := mappedAddrOf(m2); a2 != nil {
					if sameUDPAddr(a2, mapped) {
						mapping = "endpoint_independent"
					} else {
						mapping = "address_dependent"
					}
				}
			}
		}
	} else {
		// 服务器没给备用地址：换另一台公网 IP 的 STUN 比对映射
		for _, alt := range alts {
			if alt.addr.IP.Equal(cand.addr.IP) || sameUDPAddr(alt.addr, cand.addr) {
				continue
			}
			m2, from2, e2 := exchange(conn, ctx, alt.addr, 0, timeout)
			if e2 != nil || !sameUDPAddr(from2, alt.addr) || !m2.success() {
				continue
			}
			a2 := mappedAddrOf(m2)
			if a2 == nil {
				continue
			}
			if sameUDPAddr(a2, mapped) {
				mapping = "endpoint_independent"
			} else {
				mapping = "address_dependent"
			}
			break
		}
	}

	filtering := "unknown"
	if other != nil {
		m, from, e := exchange(conn, ctx, cand.addr, stunChangeIPPort, timeout)
		switch {
		case e == nil && from != nil && m.success():
			if sameUDPAddr(from, other) {
				filtering = "endpoint_independent"
			}
		case errors.Is(e, errStunTimeout):
			m2, from2, e2 := exchange(conn, ctx, cand.addr, stunChangePort, timeout)
			switch {
			case e2 == nil && from2 != nil && m2.success():
				exp := &net.UDPAddr{IP: cand.addr.IP, Port: other.Port}
				if sameUDPAddr(from2, exp) {
					filtering = "address_dependent"
				}
			case errors.Is(e2, errStunTimeout):
				filtering = "address_port_dependent"
			}
		}
	}

	res.Mapping, res.Filtering = mapping, filtering
	res.Type = classifyNAT(true, mapping, filtering)
	return res
}

// DetectNAT 依次尝试候选服务器；custom 非空时只把它当主服务器，公共服务器仅作映射比对。
func DetectNAT(ctx context.Context, custom string, timeout time.Duration) NATResult {
	if timeout <= 0 {
		timeout = natProbeTimeout
	}
	var cands []stunCandidate
	if custom != "" {
		c, ok := quickProbe(ctx, custom, timeout)
		if !ok {
			return NATResult{Error: "STUN 服务器无响应"}
		}
		cands = append(cands, c)
		for _, alt := range probeServers(ctx, defaultSTUNServers, timeout) {
			if !alt.addr.IP.Equal(c.addr.IP) {
				cands = append(cands, alt)
			}
		}
	} else {
		cands = probeServers(ctx, defaultSTUNServers, timeout)
	}
	if len(cands) == 0 {
		if ctx.Err() != nil {
			return NATResult{Error: "NAT 检测超时"}
		}
		return NATResult{Error: "STUN 服务器均无响应"}
	}
	var last NATResult
	for i, c := range cands {
		if ctx.Err() != nil {
			break
		}
		res := detectOne(ctx, c, cands[i+1:], timeout)
		if res.OK {
			return res
		}
		last = res
		if i >= 1 {
			break
		}
	}
	if last.Error == "" {
		last.Error = "NAT 检测失败"
	}
	return last
}

type natReq struct {
	Server string `json:"server"`
}

func (a *App) handleNAT(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{"servers": stunServerOptions})
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 GET / POST")
		return
	}
	body, err := readAllLimited(r, maxSmallBody)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var req natReq
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
			return
		}
	}
	server := strings.TrimSpace(req.Server)
	if server == "" {
		server = stunServerOptions[0].Value
	}
	if !isBuiltinSTUNServer(server) {
		writeErr(w, http.StatusBadRequest, "请选择内置 STUN 服务器")
		return
	}
	if a.EngineRunning() {
		writeErr(w, http.StatusConflict, "已有任务在运行，请先停止")
		return
	}
	if !a.natBusy.CompareAndSwap(false, true) {
		writeErr(w, http.StatusTooManyRequests, "NAT 检测进行中")
		return
	}
	defer a.natBusy.Store(false)
	ctx, cancel := context.WithTimeout(r.Context(), natDetectTimeout)
	defer cancel()
	writeJSON(w, http.StatusOK, DetectNAT(ctx, server, natProbeTimeout))
}
