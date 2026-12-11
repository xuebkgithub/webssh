package update

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSourcesAndFileBase(t *testing.T) {
	srcs := sourcesFor(DefaultBaseURL+"/", []string{"https://gh-proxy.com", "http://insecure.example/", "https://b.example/x/"})
	var got []string
	for _, s := range srcs {
		got = append(got, s.label+"|"+s.base)
	}
	want := []string{
		"经 gh-proxy.com|https://gh-proxy.com/" + DefaultBaseURL,
		"经 b.example|https://b.example/x/" + DefaultBaseURL,
		"直连|" + DefaultBaseURL,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("来源不对:\n got %v\nwant %v", got, want)
	}
	// 更新源不是 GitHub：加速前缀不用。
	if srcs := sourcesFor("https://dl.example/webssh", []string{"https://gh-proxy.com/"}); len(srcs) != 1 || srcs[0].base != "https://dl.example/webssh" || srcs[0].label != "" {
		t.Errorf("自己的更新源不该拼前缀: %+v", srcs)
	}
	// 程序文件按版本号取，经前缀时也一样；不是"最新版本"地址的原样用。
	const tagged = "https://github.com/xuebkgithub/webssh/releases/download/v1.2.3"
	for in, want := range map[string]string{
		DefaultBaseURL:                                tagged,
		"https://gh-proxy.com/" + DefaultBaseURL:      "https://gh-proxy.com/" + tagged,
		"https://dl.example/webssh":                   "https://dl.example/webssh",
		"https://dl.example/releases/latest/download": "https://dl.example/releases/latest/download",
	} {
		if got := fileBase(in, "1.2.3"); got != want {
			t.Errorf("fileBase(%q) = %q，应为 %q", in, got, want)
		}
	}
}

func TestNormalize(t *testing.T) {
	if m, err := NormalizeMirror(" https://gh-proxy.com "); err != nil || m != "https://gh-proxy.com/" {
		t.Errorf("%q %v", m, err)
	}
	for _, bad := range []string{"", "gh-proxy.com", "http://gh-proxy.com/", "https://u:p@x.example/", "https://x.example/?a=1"} {
		if _, err := NormalizeMirror(bad); err == nil {
			t.Errorf("前缀 %q 应被拒绝", bad)
		}
	}
	for _, ok := range []string{"", "http://127.0.0.1:7890", "socks5://user:pw@10.0.0.1:1080", "https://proxy.example:8443"} {
		if _, err := NormalizeProxy(ok); err != nil {
			t.Errorf("代理 %q 应被接受: %v", ok, err)
		}
	}
	for _, bad := range []string{"127.0.0.1:7890", "ftp://x:21", "socks4://x:1080"} {
		if _, err := NormalizeProxy(bad); err == nil {
			t.Errorf("代理 %q 应被拒绝", bad)
		}
	}
	if got := RedactProxy("socks5://user:s3cret@10.0.0.1:1080"); got != "socks5://user:***@10.0.0.1:1080" {
		t.Errorf("密码没有打码: %q", got)
	}
	if got := RedactProxy("http://127.0.0.1:7890"); got != "http://127.0.0.1:7890" {
		t.Errorf("没有密码的不该改动: %q", got)
	}
}

// fakeNet 是不经过网络的 HTTP：按主机名分给各自的处理函数，记下收到的请求。
type fakeNet struct {
	mu    sync.Mutex
	hosts map[string]func(r *http.Request) *http.Response
	seen  []string // "主机 路径 [Range]"
}

func (n *fakeNet) RoundTrip(r *http.Request) (*http.Response, error) {
	n.mu.Lock()
	line := r.URL.Host + " " + r.URL.Path
	if rg := r.Header.Get("Range"); rg != "" {
		line += " " + rg
	}
	n.seen = append(n.seen, line)
	h := n.hosts[r.URL.Host]
	n.mu.Unlock()
	if h == nil {
		return nil, errors.New("connection refused")
	}
	resp := h(r)
	resp.Request = r
	return resp, nil
}

func (n *fakeNet) requests(host string) (out []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, s := range n.seen {
		if strings.HasPrefix(s, host+" ") {
			out = append(out, strings.TrimPrefix(s, host+" "))
		}
	}
	return
}

func reply(status int, body []byte) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}
}

// cutBody 给出前 n 个字节之后报错，模拟下载到一半断开。
type cutBody struct {
	r io.Reader
}

func (c *cutBody) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err == io.EOF {
		return n, errors.New("connection reset by peer")
	}
	return n, err
}
func (c *cutBody) Close() error { return nil }

// serveFiles 像 GitHub 或加速站那样按路径的最后一段给文件，认 Range。onlyTagged 为真时，
// 程序文件只在带版本号的地址下有。
func (f *fixture) serveFiles(r *http.Request) *http.Response {
	name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	b, ok := f.files[name]
	if !ok {
		return reply(http.StatusNotFound, nil)
	}
	if rg := r.Header.Get("Range"); rg != "" {
		from, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
		return reply(http.StatusPartialContent, b[from:])
	}
	return reply(http.StatusOK, b)
}

// githubFixture 把夹具的更新源换成 GitHub 的地址，所有请求走 fakeNet。
func githubFixture(t *testing.T, mirrors ...string) (*fixture, *fakeNet) {
	oldPause := retryPause
	retryPause = time.Millisecond
	t.Cleanup(func() { retryPause = oldPause })
	f := newFixture(t, "1.0.0")
	f.publish("1.1.0")
	n := &fakeNet{hosts: map[string]func(*http.Request) *http.Response{}}
	f.u.BaseURL = DefaultBaseURL
	f.u.HTTP = &http.Client{Transport: n}
	f.u.Net = func() Net { return Net{Mirrors: mirrors} }
	return f, n
}

func logText(f *fixture) string {
	var b strings.Builder
	if t := f.u.Snapshot(0).Task; t != nil {
		for _, l := range t.Logs {
			b.WriteString(l.Msg + "\n")
		}
	}
	return b.String()
}

// 第一个加速前缀不通时换下一个；能用的那个之后排在最前面；直连没有被碰过。
// 程序文件从带版本号的地址取。
func TestMirrorFallback(t *testing.T) {
	f, n := githubFixture(t, "https://bad.example/", "https://good.example/")
	n.hosts["bad.example"] = func(*http.Request) *http.Response { return reply(http.StatusBadGateway, nil) }
	n.hosts["good.example"] = f.serveFiles
	ctx := context.Background()
	info, err := f.u.Check(ctx)
	if err != nil || !info.Available {
		t.Fatalf("%+v %v", info, err)
	}
	if err := f.u.Download(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.u.Info().Staged {
		t.Fatal("应当下载好了")
	}
	if len(n.requests("github.com")) != 0 {
		t.Errorf("前缀能用时不该直连: %v", n.requests("github.com"))
	}
	if got := n.requests("bad.example"); len(got) != 1 {
		t.Errorf("坏的前缀只该试一次，之后先用好的: %v", got)
	}
	wantFile := "/https://github.com/xuebkgithub/webssh/releases/download/v1.1.0/" + LocalAssetName()
	got := n.requests("good.example")
	if len(got) != 3 || got[2] != wantFile || !strings.HasSuffix(got[0], "/releases/latest/download/manifest.json") {
		t.Errorf("请求不对: %v", got)
	}
}

// 加速前缀全都不通：回落到直连。
func TestMirrorsAllFailThenDirect(t *testing.T) {
	f, n := githubFixture(t, "https://bad.example/")
	n.hosts["github.com"] = f.serveFiles
	info, err := f.u.Check(context.Background())
	if err != nil || !info.Available {
		t.Fatalf("%+v %v", info, err)
	}
	if err := f.u.Download(context.Background()); err != nil || !f.u.Info().Staged {
		t.Fatalf("直连应当下载成功: %v", err)
	}
	if len(n.requests("github.com")) != 3 {
		t.Errorf("直连的请求: %v", n.requests("github.com"))
	}
}

// 都不通：报错，错误里不带一长串地址。
func TestAllSourcesFail(t *testing.T) {
	f, _ := githubFixture(t, "https://bad.example/")
	_, err := f.u.Check(context.Background())
	if err == nil || strings.Contains(err.Error(), "https://") {
		t.Fatalf("应当失败，错误里不带地址: %v", err)
	}
}

// 下载到一半断开：带着已经下到的部分，用 Range 接着下。
func TestDownloadResumes(t *testing.T) {
	f, n := githubFixture(t)
	bin := f.files[LocalAssetName()]
	half := len(bin) / 2
	first := true
	n.hosts["github.com"] = func(r *http.Request) *http.Response {
		if strings.HasSuffix(r.URL.Path, LocalAssetName()) && first {
			first = false
			resp := reply(http.StatusOK, nil)
			resp.Body = &cutBody{r: bytes.NewReader(bin[:half])}
			return resp
		}
		return f.serveFiles(r)
	}
	if _, err := f.u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.u.Download(context.Background()); err != nil || !f.u.Info().Staged {
		t.Fatalf("应当续传成功: %v", err)
	}
	got := n.requests("github.com")
	if want := fmt.Sprintf("bytes=%d-", half); !strings.HasSuffix(got[len(got)-1], want) {
		t.Errorf("第二次请求应当带 Range %s: %v", want, got)
	}
}

// 服务器不认 Range，回的是整个文件：从头收，不会拼出一个错的文件。
func TestDownloadRangeIgnored(t *testing.T) {
	f, n := githubFixture(t)
	bin := f.files[LocalAssetName()]
	calls := 0
	n.hosts["github.com"] = func(r *http.Request) *http.Response {
		if !strings.HasSuffix(r.URL.Path, LocalAssetName()) {
			return f.serveFiles(r)
		}
		if calls++; calls == 1 {
			resp := reply(http.StatusOK, nil)
			resp.Body = &cutBody{r: bytes.NewReader(bin[:len(bin)/2])}
			return resp
		}
		return reply(http.StatusOK, bin)
	}
	if _, err := f.u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.u.Download(context.Background()); err != nil || !f.u.Info().Staged {
		t.Fatalf("应当下载成功: %v", err)
	}
}

// 一直断：同一个来源上重试用尽后失败，不会无限重试。
func TestDownloadGivesUp(t *testing.T) {
	f, n := githubFixture(t)
	n.hosts["github.com"] = func(r *http.Request) *http.Response {
		if strings.HasSuffix(r.URL.Path, LocalAssetName()) {
			resp := reply(http.StatusOK, nil)
			resp.Body = &cutBody{r: bytes.NewReader(nil)}
			return resp
		}
		return f.serveFiles(r)
	}
	if _, err := f.u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.u.Download(context.Background()); err == nil {
		t.Fatal("应当失败")
	}
	files := 0
	for _, r := range n.requests("github.com") {
		if strings.Contains(r, LocalAssetName()) {
			files++
		}
	}
	if files != fileRetries+1 {
		t.Errorf("应当一共试 %d 次，实际 %d 次", fileRetries+1, files)
	}
}

// 加速站给的是旧清单（有缓存）：签名是对的，但版本不比现在高，不会降级。
func TestStaleMirrorNoDowngrade(t *testing.T) {
	f, n := githubFixture(t, "https://stale.example/")
	stale := map[string][]byte{}
	f.publish("0.9.0")
	for k, v := range f.files {
		stale[k] = v
	}
	f.publish("1.1.0")
	n.hosts["github.com"] = f.serveFiles
	n.hosts["stale.example"] = func(r *http.Request) *http.Response {
		return reply(http.StatusOK, stale[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]])
	}
	info, err := f.u.Check(context.Background())
	if err != nil || info.Available || info.Latest != "0.9.0" {
		t.Fatalf("旧清单不该带来更新: %+v %v", info, err)
	}
}

// 加速站改了程序文件：校验不过，不会装上。
func TestTamperedMirrorRejected(t *testing.T) {
	f, n := githubFixture(t, "https://evil.example/")
	n.hosts["evil.example"] = func(r *http.Request) *http.Response {
		if strings.HasSuffix(r.URL.Path, LocalAssetName()) {
			return reply(http.StatusOK, []byte("binary 6.6.6"))
		}
		return f.serveFiles(r)
	}
	if _, err := f.u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.u.Download(context.Background()); !errors.Is(err, ErrBadFile) || f.u.Info().Staged {
		t.Fatalf("被改过的文件应当校验失败: %v", err)
	}
	// 改了清单的：签名不过。
	n.hosts["evil.example"] = func(r *http.Request) *http.Response {
		if strings.HasSuffix(r.URL.Path, "manifest.json") {
			return reply(http.StatusOK, []byte(`{"version":"9.9.9"}`))
		}
		return f.serveFiles(r)
	}
	f.u.goodSource = ""
	if _, err := f.u.Check(context.Background()); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("被改过的清单应当验签失败: %v", err)
	}
}

// 任务日志里写明走的是哪个来源，代理的密码不出现。
func TestLogsNameSourceAndHidePassword(t *testing.T) {
	f, n := githubFixture(t, "https://bad.example/", "https://good.example/")
	n.hosts["bad.example"] = func(*http.Request) *http.Response { return reply(http.StatusBadGateway, nil) }
	n.hosts["good.example"] = f.serveFiles
	f.u.HTTP = nil // 这样才会走"经代理"的那条日志；下面马上换回来
	f.u.Net = func() Net {
		return Net{Mirrors: []string{"https://bad.example/", "https://good.example/"}, Proxy: "socks5://me:s3cret@127.0.0.1:1"}
	}
	f.u.Start(TaskCheck)
	f.u.Wait()
	text := logText(f)
	if strings.Contains(text, "s3cret") || !strings.Contains(text, "me:***@127.0.0.1") {
		t.Errorf("日志里的代理地址应当打码:\n%s", text)
	}
	f.u.HTTP = &http.Client{Transport: n}
	f.u.Start(TaskCheck)
	f.u.Wait()
	text = logText(f)
	if !strings.Contains(text, "经 bad.example下载 manifest.json 失败（HTTP 502），改为经 good.example") || !strings.Contains(text, "经 good.example读到了版本清单") {
		t.Errorf("日志应当写明换了来源:\n%s", text)
	}
}

// 客户端不读环境变量代理：NoEnvProxy 时没有配置代理就是直连；默认行为（Agent、Relay）不变。
func TestNewClientNoEnvProxy(t *testing.T) {
	tr := func(n Net) *http.Transport {
		c, err := newClientNet(n)
		if err != nil {
			t.Fatal(err)
		}
		return c.Transport.(*http.Transport)
	}
	if tr(Net{NoEnvProxy: true}).Proxy != nil {
		t.Error("NoEnvProxy 且没配代理时 Proxy 应为 nil")
	}
	if tr(Net{}).Proxy == nil {
		t.Error("默认应沿用环境变量代理")
	}
	if tr(Net{Proxy: "http://127.0.0.1:1", NoEnvProxy: true}).Proxy == nil {
		t.Error("配置了代理时应经代理")
	}
}
