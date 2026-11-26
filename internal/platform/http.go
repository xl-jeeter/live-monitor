package platform

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"time"
)

// BrowserUA 统一的浏览器 UA。四个平台的风控都会拦截默认 Go UA。
const BrowserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"

// DefaultTimeout 单次请求超时（题目要求 10 秒）
const DefaultTimeout = 10 * time.Second

// maxBodySize 限制单次响应体大小，防止异常响应把内存打爆（抖音正常响应约 600KB）
const maxBodySize = 8 << 20 // 8 MiB

// HTTPClient 四个平台共用的 HTTP 工具，负责：
//   - 统一 UA / 超时
//   - 失败自动重试 1 次（网络错误、5xx、429）
//   - 带 Cookie 的请求（抖音 ttwid 会话需要独立 jar）
type HTTPClient struct {
	Client *http.Client

	// 重试退避基数，测试里会调小
	retryBackoff time.Duration
}

// NewHTTPClient 创建默认客户端
func NewHTTPClient() *HTTPClient {
	return &HTTPClient{
		Client: &http.Client{
			Timeout: DefaultTimeout,
			// 不自动跟随重定向到其他域时保留 Cookie，抖音落地页 302 需要
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("重定向次数过多")
				}
				return nil
			},
		},
		retryBackoff: 800 * time.Millisecond,
	}
}

// NewSessionClient 创建一个带 CookieJar 的客户端，用于抖音这类需要
// 先访问落地页拿 ttwid、再带 Cookie 调用接口的场景。
func NewSessionClient() *HTTPClient {
	c := NewHTTPClient()
	jar, _ := cookiejar.New(nil)
	c.Client.Jar = jar
	return c
}

// Request 一次请求的描述
type Request struct {
	Method string
	URL    string
	Header map[string]string
	Body   []byte
}

// Do 执行请求并返回响应体。遇到网络错误 / 5xx / 429 会自动重试 1 次。
// 非 2xx 的 4xx 不重试（重试也没意义），直接返回错误。
func (c *HTTPClient) Do(ctx context.Context, r Request) (body []byte, statusCode int, respHeader http.Header, err error) {
	if r.Method == "" {
		r.Method = http.MethodGet
	}

	var lastErr error
	// 总共尝试 2 次：首次 + 重试 1 次
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, 0, nil, ctx.Err()
			case <-time.After(c.retryBackoff):
			}
		}

		body, statusCode, respHeader, lastErr = c.doOnce(ctx, r)
		if lastErr == nil {
			return body, statusCode, respHeader, nil
		}
		// 4xx（除 429）不重试
		var ne retryableError
		if !errors.As(lastErr, &ne) {
			return body, statusCode, respHeader, lastErr
		}
	}
	return body, statusCode, respHeader, fmt.Errorf("请求失败（已重试 1 次）: %w", lastErr)
}

// retryableError 标记可重试的错误
type retryableError struct{ err error }

func (e retryableError) Error() string { return e.err.Error() }
func (e retryableError) Unwrap() error { return e.err }

func (c *HTTPClient) doOnce(ctx context.Context, r Request) ([]byte, int, http.Header, error) {
	var bodyReader io.Reader
	if len(r.Body) > 0 {
		bodyReader = bytes.NewReader(r.Body)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, r.URL, bodyReader)
	if err != nil {
		return nil, 0, nil, err
	}
	req.Header.Set("User-Agent", BrowserUA)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	for k, v := range r.Header {
		req.Header.Set(k, v)
	}

	resp, err := c.Client.Do(req)
	if err != nil {
		// 网络错误、超时都可以重试
		return nil, 0, nil, retryableError{err}
	}
	defer resp.Body.Close()

	// 限制读取大小
	limited := io.LimitReader(resp.Body, maxBodySize)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, resp.StatusCode, resp.Header, retryableError{err}
	}

	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return body, resp.StatusCode, resp.Header, retryableError{
			fmt.Errorf("HTTP %d", resp.StatusCode),
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return body, resp.StatusCode, resp.Header,
			fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet(body))
	}
	return body, resp.StatusCode, resp.Header, nil
}

func snippet(b []byte) string {
	s := string(b)
	if len(s) > 256 {
		return s[:256] + "..."
	}
	return s
}
