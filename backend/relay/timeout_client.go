package relay

import (
	"net/http"
	"sync/atomic"
	"time"

	"github.com/elysia-api/backend/internal/outbound"
)

// dynamicTimeoutClient 封装可运行时替换的 *http.Client。
// admin 面板修改 httpTimeout 后通过 SetTimeout 即时生效，无需重启进程
// （http.Client.Timeout 在构造时固化，运行中原地改写字段存在数据竞争）。
// Transport 全程共享（http.Transport 并发安全），仅整体替换 Client 指针；
// 热路径读取走原子指针，零锁竞争。流式路径不设 Timeout，不走此类型。
type dynamicTimeoutClient struct {
	client    atomic.Pointer[http.Client]
	transport http.RoundTripper
}

func newDynamicTimeoutClient(timeout time.Duration) *dynamicTimeoutClient {
	transport := outbound.NewSecureTransport()
	client := &http.Client{Transport: transport, CheckRedirect: disallowRedirect}
	if timeout > 0 {
		client.Timeout = timeout
	}
	c := &dynamicTimeoutClient{transport: transport}
	c.client.Store(client)
	return c
}

// Do 用当前生效的 client 发送请求。
func (c *dynamicTimeoutClient) Do(req *http.Request) (*http.Response, error) {
	return c.client.Load().Do(req)
}

// SetTimeout 以新超时整体替换 client；d <= 0 表示不限制。
func (c *dynamicTimeoutClient) SetTimeout(d time.Duration) {
	client := &http.Client{Transport: c.transport, CheckRedirect: disallowRedirect}
	if d > 0 {
		client.Timeout = d
	}
	c.client.Store(client)
}
