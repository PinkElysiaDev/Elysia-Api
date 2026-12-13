package outbound

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"weak"

	log "github.com/elysia-api/backend/logging"
)

// DefaultDeniedIPRanges 是出站禁止 IP 段的预置默认（CIDR）：
// 环回、私网、组播、未指定、链路本地、
// CGNAT、文档/基准/保留段及对应 IPv6 段。列表整体可配置（config 的
// outbound.deniedIpRanges）：用户可在运行时配置页增删段（例如放行本机
// 127.0.0.1 上游时移除 127.0.0.0/8），清空即全放行。
var DefaultDeniedIPRanges = []string{
	"0.0.0.0/8",       // 未指定 + 本网络
	"10.0.0.0/8",      // RFC1918 私网
	"100.64.0.0/10",   // CGNAT 运营商级 NAT
	"127.0.0.0/8",     // 环回
	"169.254.0.0/16",  // 链路本地（含云元数据 169.254.169.254）
	"172.16.0.0/12",   // RFC1918 私网
	"192.0.2.0/24",    // TEST-NET-1（文档/示例）
	"192.168.0.0/16",  // RFC1918 私网
	"198.18.0.0/15",   // 基准测试段（Clash/Mihomo TUN fake-ip）
	"198.51.100.0/24", // TEST-NET-2
	"203.0.113.0/24",  // TEST-NET-3
	"224.0.0.0/4",     // 组播
	"240.0.0.0/4",     // 保留（含 fake-ip 备用段）
	"::1/128",         // IPv6 环回
	"::/128",          // IPv6 未指定
	"fc00::/7",        // IPv6 唯一本地地址
	"fe80::/10",       // IPv6 链路本地
	"ff00::/8",        // IPv6 组播
}

// allowPrivateDial 仅供测试开启：完全放行出站连接，以便用 httptest 的
// 127.0.0.1 上游做端到端测试。生产恒为 false。
var allowPrivateDial atomic.Bool

// SetAllowPrivateDial 切换是否完全放行出站连接（跳过禁止列表）。仅测试调用。
func SetAllowPrivateDial(allow bool) { allowPrivateDial.Store(allow) }

// deniedIPRanges 是配置驱动的禁止出站 IP 段（已解析的 CIDR），由 server 层
// 在启动/热重载/admin 改配置/agent 改配置后调用 SetDeniedIPRanges 下发。
// 连接时校验（secureControl）与 URL 预校验（ValidateBaseURL）
// 共用同一份判定，两层同时生效。空列表 = 全放行。
var (
	deniedIPRanges         atomic.Pointer[[]*net.IPNet]
	deniedIPRangesGen      atomic.Uint64
	activeTransportsMu     sync.Mutex
	activeSecureTransports []weak.Pointer[outboundTransport]
)

func init() {
	SetDeniedIPRanges(DefaultDeniedIPRanges)
}

func registerSecureTransport(t *outboundTransport) {
	activeTransportsMu.Lock()
	defer activeTransportsMu.Unlock()
	kept := activeSecureTransports[:0]
	for _, wp := range activeSecureTransports {
		if wp.Value() != nil {
			kept = append(kept, wp)
		}
	}
	activeSecureTransports = append(kept, weak.Make(t))
}

func closeIdleSecureTransports() {
	activeTransportsMu.Lock()
	kept := activeSecureTransports[:0]
	live := make([]*outboundTransport, 0, len(activeSecureTransports))
	for _, wp := range activeSecureTransports {
		if tr := wp.Value(); tr != nil {
			kept = append(kept, wp)
			live = append(live, tr)
		}
	}
	activeSecureTransports = kept
	activeTransportsMu.Unlock()
	for _, tr := range live {
		tr.CloseIdleConnections()
	}
}

// SetDeniedIPRanges 整体替换禁止出站 IP 段。非法 CIDR 条目跳过并记日志
// （不因个别坏条目让整份配置失效）；全部条目非法时列表为空 = 全放行，
// 调用方（admin/agent 工具）应在上游先做逐条校验避免这种情况静默发生。
func SetDeniedIPRanges(ranges []string) {
	parsed := make([]*net.IPNet, 0, len(ranges))
	for _, entry := range ranges {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if _, ipNet, err := net.ParseCIDR(entry); err == nil {
			parsed = append(parsed, ipNet)
		} else {
			log.Warn().Str("component", "outbound_policy").Str("cidr", entry).Err(err).Msg("ignoring invalid CIDR")
		}
	}
	deniedIPRanges.Store(&parsed)
	deniedIPRangesGen.Add(1)
	closeIdleSecureTransports()
}

// secureControl 是 net.Dialer.Control 回调：在 DNS 解析之后、实际 connect 之前，
// 拿到「将要连接的真实 IP:port」并校验。这关掉了 DNS rebinding 的 TOCTOU 窗口——
// 校验的就是即将连接的那个 IP，而非更早一次独立解析的结果。
func secureControl(network, address string, _ syscall.RawConn) error {
	if allowPrivateDial.Load() {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// Control 阶段 address 已是解析后的 IP；解析不出 IP 视为异常，拒绝。
		return fmt.Errorf("refused to dial non-IP address %q", address)
	}
	if IsDeniedIP(ip) {
		return fmt.Errorf("refused to dial denied IP %s (see outbound.deniedIpRanges)", ip.String())
	}
	return nil
}

// NewSecureTransport 导出带连接时 SSRF 校验的 http.Transport，供 server 层
// 非转发出站路径（健康探测等）复用同一份拨号防护——裸 http.Client 跟随
// 重定向时无连接级校验，可能被引到内网/元数据地址。
func NewSecureTransport(proxyOverride ...string) http.RoundTripper {
	transport := &outboundTransport{}
	if len(proxyOverride) > 0 {
		transport.override = strings.TrimSpace(proxyOverride[0])
	}
	registerSecureTransport(transport)
	return transport
}

// newDirectTransport 构造带连接时 SSRF 校验的 http.Transport。
// 所有上游适配器（OpenAI/Claude/Gemini）共用，确保出站连接的目标 IP
// 在 connect 时被校验，杜绝 rebinding 绕过。
// 出站连接池参数：全站共享传输层的调优锚点。
const (
	secureDialTimeout     = 30 * time.Second
	secureDialKeepAlive   = 30 * time.Second
	secureMaxIdleConns    = 128
	secureIdlePerHost     = 64
	secureIdleConnTimeout = 90 * time.Second
	secureBufferBytes     = 16 << 10
)

func newDirectTransport() *http.Transport {
	dialer := &net.Dialer{
		Timeout:   secureDialTimeout,
		KeepAlive: secureDialKeepAlive,
		Control:   secureControl,
	}
	return &http.Transport{
		DialContext:         dialer.DialContext,
		MaxIdleConns:        secureMaxIdleConns,
		MaxIdleConnsPerHost: secureIdlePerHost,
		IdleConnTimeout:     secureIdleConnTimeout,
		WriteBufferSize:     secureBufferBytes,
		ReadBufferSize:      secureBufferBytes,
	}
}

// IsDeniedIP 判定 IP 是否落在配置的禁止出站段内。除静态 CIDR 匹配外，
// IPv6 过渡与兼容地址（6to4/NAT64/Teredo/IPv4-compatible/SIIT IPv4-translated）
// 会解包内嵌 IPv4 递归判定——它们在 IPv6 报文里内嵌一个 IPv4 地址，To4() 对其返回 nil
// （非 v4 映射形式），从而绕过 v4 段表（例如 2002:a9fe:a9fe:: 内嵌 169.254.169.254）。
// ip 为 nil 视为异常，拒绝。
func IsDeniedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if current := deniedIPRanges.Load(); current != nil {
		for _, ipNet := range *current {
			if ipNet.Contains(ip) {
				return true
			}
		}
	}
	if embedded := extractEmbeddedIPv4(ip); embedded != nil {
		return IsDeniedIP(embedded)
	}
	return false
}

func extractEmbeddedIPv4(ip net.IP) net.IP {
	if len(ip) != net.IPv6len || ip.To4() != nil {
		return nil
	}
	switch {
	case ip[0] == 0x20 && ip[1] == 0x02:
		// 2002::/16 6to4: bytes 2..5
		return net.IPv4(ip[2], ip[3], ip[4], ip[5])
	case ip[0] == 0x00 && ip[1] == 0x64 && ip[2] == 0xff && ip[3] == 0x9b:
		// 64:ff9b::/96 NAT64: bytes 12..15
		return net.IPv4(ip[12], ip[13], ip[14], ip[15])
	case ip[0] == 0x20 && ip[1] == 0x01 && ip[2] == 0x00 && ip[3] == 0x00:
		// 2001::/32 Teredo: inverted bytes 12..15
		return net.IPv4(^ip[12], ^ip[13], ^ip[14], ^ip[15])
	case hasZeroPrefix(ip, 12):
		// ::/96 deprecated IPv4-compatible (RFC 4291 §2.5.5.1), excluding :: and ::1.
		if ip[12] == 0 && ip[13] == 0 && ip[14] == 0 && (ip[15] == 0 || ip[15] == 1) {
			return nil
		}
		return net.IPv4(ip[12], ip[13], ip[14], ip[15])
	case hasZeroPrefix(ip, 8) && ip[8] == 0xff && ip[9] == 0xff && ip[10] == 0x00 && ip[11] == 0x00:
		// ::ffff:0:0:0/96 SIIT IPv4-translated (RFC 2765): bytes 12..15.
		return net.IPv4(ip[12], ip[13], ip[14], ip[15])
	default:
		return nil
	}
}

func hasZeroPrefix(ip net.IP, length int) bool {
	for i := range length {
		if ip[i] != 0 {
			return false
		}
	}
	return true
}
