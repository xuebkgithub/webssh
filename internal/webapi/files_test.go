package webapi

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/files"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/sshx/sshtest"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// raw 发一个不走 JSON 的请求（上传、下载），返回状态码、响应头和响应体。
func (h *harness) raw(method, path string, body []byte, headers ...string) (int, http.Header, []byte) {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.ts.URL+"/api/v1"+path, bytes.NewReader(body))
	req.Header.Set("Origin", h.ts.URL)
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := h.http.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b
}

// fileHost 起一台提供 SFTP 的测试主机，录成资产，返回资产 ID、主机和它的主目录。
func fileHost(t *testing.T, h *harness, name string, withSFTP bool) (string, *sshtest.Server, string) {
	t.Helper()
	sshd := sshtest.Start(t, "host-pw", nil)
	home := t.TempDir()
	// macOS 上临时目录是个软链接，主机报出来的是解开之后的路径。
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	if withSFTP {
		sshd.ServeSFTP(home)
	}
	host, port, _ := strings.Cut(sshd.Addr, ":")
	p, _ := strconv.Atoi(port)
	created := h.must("POST", "/assets", map[string]any{"name": name, "host": host, "port": p, "username": "u", "password": "host-pw"})
	return created["id"].(string), sshd, home
}

// 文件会话：打开、浏览、各种操作、分段上传与续传、下载与 Range、日志、连接中断。
func TestFiles(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 文件"
	email := vaulttest.Register(t, base, password)
	logFile := filepath.Join(t.TempDir(), "files.log")
	fileLogs, err := logx.Open(logFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fileLogs.Close)
	mainLogs, _ := logx.Open("", nil)
	h := newHarnessWithLogs(t, mainLogs)
	h.api.SetFileLogs(fileLogs)
	h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
	h.must("POST", "/login", map[string]any{"password": password})

	// 没有开 SFTP 的主机：登录成功但打不开文件，不留下会话。
	plainID, plain, _ := fileHost(t, h, "没有SFTP", false)
	h.expect("POST", "/files", map[string]any{"assetId": plainID, "acceptHostKey": ssh.FingerprintSHA256(plain.HostKey.PublicKey())}, 502, "FILE_NO_SFTP")
	if n := len(h.must("GET", "/sessions", nil)["sessions"].([]any)); n != 0 {
		t.Fatalf("打不开文件时不应留下会话: %d", n)
	}

	id, sshd, home := fileHost(t, h, "文件机", true)
	fp := ssh.FingerprintSHA256(sshd.HostKey.PublicKey())
	// 首次连接同样要确认指纹。
	h.expect("POST", "/files", map[string]any{"assetId": id}, 409, "HOST_KEY_UNKNOWN")
	res := h.must("POST", "/files", map[string]any{"assetId": id, "acceptHostKey": fp})
	info := res["session"].(map[string]any)
	sid := info["id"].(string)
	if info["kind"] != "files" || info["assetId"] != id || info["path"] != "direct" {
		t.Fatalf("会话信息不对: %v", info)
	}
	base0 := "/files/" + sid + "/slots/0"
	enc := url.QueryEscape

	// 终端会话上不能做文件操作；没有的栏、没有的操作也不行。
	term := h.must("POST", "/sessions", map[string]any{"assetId": id, "cols": 80, "rows": 24})["session"].(map[string]any)["id"].(string)
	h.expect("GET", "/files/"+term+"/slots/0/list", nil, 404, "SESSION_GONE")
	h.must("DELETE", "/sessions/"+term, nil)
	h.expect("GET", "/files/"+sid+"/slots/1/list", nil, 400, "BAD_REQUEST")
	h.expect("GET", base0+"/nope", nil, 404, "NOT_FOUND")
	h.expect("GET", base0+"/mkdir", nil, 404, "NOT_FOUND")

	// 打开时是主目录（D52）。
	os.WriteFile(filepath.Join(home, "a.txt"), []byte("hello"), 0o640)
	os.Mkdir(filepath.Join(home, "zdir"), 0o755)
	os.Symlink("zdir", filepath.Join(home, "link"))
	ls := h.must("GET", base0+"/list", nil)
	if ls["path"] != home || ls["home"] != home {
		t.Fatalf("默认目录应是主目录 %s: %v", home, ls)
	}
	entries := ls["entries"].([]any)
	names := []string{}
	for _, e := range entries {
		m := e.(map[string]any)
		names = append(names, fmt.Sprintf("%s:%s", m["name"], m["type"]))
	}
	// 目录（含指向目录的链接）在前。
	if strings.Join(names, " ") != "link:link zdir:dir a.txt:file" {
		t.Fatalf("目录内容或顺序不对: %v", names)
	}
	if l := entries[0].(map[string]any); l["target"] != "zdir" || l["targetDir"] != true {
		t.Fatalf("链接信息不对: %v", l)
	}
	if f := entries[2].(map[string]any); f["size"] != float64(5) || f["mode"] != float64(0o640) {
		t.Fatalf("文件属性不对: %v", f)
	}
	h.expect("GET", base0+"/list?path="+enc("/没有这个目录"), nil, 404, "FILE_NOT_FOUND")

	// 新建、改名、移动、权限、链接、删除。
	h.must("POST", base0+"/mkdir", map[string]any{"path": "新目录"})
	h.expect("POST", base0+"/mkdir", map[string]any{"path": "新目录"}, 409, "FILE_EXISTS")
	h.must("POST", base0+"/rename", map[string]any{"from": "a.txt", "to": "新目录/b.txt"})
	if b, _ := os.ReadFile(filepath.Join(home, "新目录", "b.txt")); string(b) != "hello" {
		t.Fatal("移动后内容不对")
	}
	os.WriteFile(filepath.Join(home, "c.txt"), []byte("c"), 0o600)
	h.expect("POST", base0+"/rename", map[string]any{"from": "c.txt", "to": "新目录/b.txt"}, 409, "FILE_EXISTS")
	h.must("POST", base0+"/rename", map[string]any{"from": "c.txt", "to": "新目录/b.txt", "overwrite": true})
	if b, _ := os.ReadFile(filepath.Join(home, "新目录", "b.txt")); string(b) != "c" {
		t.Fatal("覆盖后内容不对")
	}
	h.must("POST", base0+"/chmod", map[string]any{"path": "新目录/b.txt", "mode": 0o644})
	if st := h.must("GET", base0+"/stat?path="+enc("新目录/b.txt"), nil)["entry"].(map[string]any); st["mode"] != float64(0o644) {
		t.Fatalf("权限没有改: %v", st)
	}
	h.expect("POST", base0+"/chmod", map[string]any{"path": "新目录/b.txt", "mode": 0o77777}, 400, "BAD_REQUEST")
	h.must("POST", base0+"/symlink", map[string]any{"path": "ln", "target": "新目录/b.txt"})
	if tgt, _ := os.Readlink(filepath.Join(home, "ln")); tgt != "新目录/b.txt" {
		t.Fatalf("链接不对: %q", tgt)
	}
	h.expect("POST", base0+"/remove", map[string]any{"path": "新目录"}, 409, "FILE_FAILED")
	h.must("POST", base0+"/remove", map[string]any{"path": "ln"})
	if _, err := os.Stat(filepath.Join(home, "新目录", "b.txt")); err != nil {
		t.Fatal("删链接不应删掉它指向的文件")
	}
	h.must("POST", base0+"/remove", map[string]any{"path": "新目录", "recursive": true})
	h.expect("POST", base0+"/remove", map[string]any{"path": home, "recursive": true}, 502, "FILE_FAILED")
	if _, err := os.Stat(home); err != nil {
		t.Fatal("主目录不应被删除")
	}

	// 上传：分三段，中间模拟断了重来——位置对不上时服务端说出实际的长度。
	data := make([]byte, 300<<10)
	rand.Read(data)
	up := func(offset int, chunk []byte, extra string) (int, map[string]any) {
		code, _, body := h.raw("PUT", fmt.Sprintf("%s/upload?path=%s&offset=%d&total=%d&mtime=1700000000000%s", base0, enc("up/大文件.bin"), offset, len(data), extra), chunk)
		var out map[string]any
		json.Unmarshal(body, &out)
		return code, out
	}
	h.must("POST", base0+"/mkdir", map[string]any{"path": "up"})
	if code, out := up(0, data[:100<<10], ""); code != 200 || out["done"] != false || out["size"] != float64(100<<10) {
		t.Fatalf("第一段: %d %v", code, out)
	}
	part := filepath.Join(home, "up", "大文件.bin"+files.PartSuffix)
	if fi, err := os.Stat(part); err != nil || fi.Size() != 100<<10 {
		t.Fatalf("传到一半应该只有临时文件: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "up", "大文件.bin")); err == nil {
		t.Fatal("没传完不应出现正式的文件")
	}
	if code, out := up(150<<10, data[150<<10:200<<10], ""); code != 409 || out["code"] != "FILE_OFFSET" || out["partSize"] != float64(100<<10) {
		t.Fatalf("位置对不上: %d %v", code, out)
	}
	if probe := h.must("GET", base0+"/upload?path="+enc("up/大文件.bin"), nil); probe["partSize"] != float64(100<<10) || probe["exists"] != false {
		t.Fatalf("查询进度: %v", probe)
	}
	if code, out := up(100<<10, data[100<<10:200<<10], ""); code != 200 || out["size"] != float64(200<<10) {
		t.Fatalf("第二段: %d %v", code, out)
	}
	if code, out := up(200<<10, data[200<<10:], ""); code != 200 || out["done"] != true {
		t.Fatalf("第三段: %d %v", code, out)
	}
	got, _ := os.ReadFile(filepath.Join(home, "up", "大文件.bin"))
	if !bytes.Equal(got, data) {
		t.Fatal("上传的内容和原文件不一样")
	}
	if _, err := os.Stat(part); err == nil {
		t.Fatal("传完后临时文件应该没有了")
	}
	if fi, _ := os.Stat(filepath.Join(home, "up", "大文件.bin")); fi.ModTime().UnixMilli() != 1700000000000 {
		t.Fatalf("修改时间没有保留: %v", fi.ModTime())
	}
	// 同名文件：不说覆盖就拒绝，原文件不动。
	if code, out := up(0, data[:10], ""); code != 409 || out["code"] != "FILE_EXISTS" {
		t.Fatalf("同名: %d %v", code, out)
	}
	if code, out := up(0, data, "&overwrite=1"); code != 200 || out["done"] != true {
		t.Fatalf("覆盖: %d %v", code, out)
	}
	// 空文件。
	if code, _, body := h.raw("PUT", base0+"/upload?path=empty&offset=0&total=0", []byte{}); code != 200 || !strings.Contains(string(body), `"done":true`) {
		t.Fatalf("空文件: %d %s", code, body)
	}
	if fi, err := os.Stat(filepath.Join(home, "empty")); err != nil || fi.Size() != 0 {
		t.Fatalf("空文件没有建出来: %v", err)
	}
	// 上传的请求体只接受二进制类型；表单发不出来的类型，跨站请求也发不出来。
	if code, _, _ := h.raw("PUT", base0+"/upload?path=x&offset=0&total=1", []byte("x"), "Content-Type", "text/plain"); code != 415 {
		t.Fatalf("文本类型的上传应被拒绝: %d", code)
	}
	if code, _, _ := h.raw("PUT", base0+"/upload?path=x&offset=0&total=1", []byte("x"), "Origin", "http://evil.example"); code != 403 {
		t.Fatalf("跨站的上传应被拒绝: %d", code)
	}

	// 下载：整个、一段（续传）、目录不能下。按附件返回，类型固定为二进制。
	os.WriteFile(filepath.Join(home, "页面.html"), []byte("<script>alert(1)</script>"), 0o644)
	code, hdr, body := h.raw("GET", base0+"/download?path="+enc("页面.html"), nil)
	if code != 200 || string(body) != "<script>alert(1)</script>" {
		t.Fatalf("下载: %d %q", code, body)
	}
	if hdr.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(hdr.Get("Content-Disposition"), "attachment;") ||
		!strings.Contains(hdr.Get("Content-Disposition"), url.PathEscape("页面.html")) || hdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("下载的响应头不对: %v", hdr)
	}
	code, hdr, body = h.raw("GET", base0+"/download?path="+enc("up/大文件.bin"), nil, "Range", "bytes=1000-1999")
	if code != 206 || !bytes.Equal(body, data[1000:2000]) || hdr.Get("Content-Range") != fmt.Sprintf("bytes 1000-1999/%d", len(data)) {
		t.Fatalf("分段下载: %d %d %q", code, len(body), hdr.Get("Content-Range"))
	}
	code, _, body = h.raw("GET", base0+"/download?path="+enc("up/大文件.bin"), nil)
	if code != 200 || !bytes.Equal(body, data) {
		t.Fatalf("下载大文件: %d %d", code, len(body))
	}
	h.expect("GET", base0+"/download?path=up", nil, 400, "FILE_IS_DIR")
	h.expect("GET", base0+"/download?path=nope", nil, 404, "FILE_NOT_FOUND")

	// 文件日志：每个操作一条，带机器和路径；列目录不记；不在主日志里；没有内容。
	logs := h.must("GET", "/logs?source=files&machine="+id, nil)
	text := ""
	for _, e := range logs["entries"].([]any) {
		m := e.(map[string]any)
		if m["component"] != "files" || m["machineName"] != "文件机" {
			t.Fatalf("文件日志的模块或机器不对: %v", m)
		}
		text += m["msg"].(string) + "\n"
	}
	for _, want := range []string{"已打开文件会话", "新建目录 ", "改名或移动 ", "overwrite=true", "改权限 ", "mode=0644", "改权限失败", "建链接 ",
		"删除失败", "删除 ", "recursive=true", "开始上传 ", "上传完成 ", "上传失败", "code=FILE_EXISTS", "下载完成 ", "range=\"bytes=1000-1999\"", "下载失败", "大文件.bin"} {
		if !strings.Contains(text, want) {
			t.Fatalf("文件日志里少了 %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "list") || strings.Contains(text, "alert(1)") || strings.Count(text, "开始上传 ") != 4 {
		t.Fatalf("文件日志里有不该有的内容:\n%s", text)
	}
	if n := strings.Count(text, "上传完成 "); n != 3 {
		t.Fatalf("上传完成应记 3 次（分段的只记一次），得到 %d", n)
	}
	for _, e := range h.must("GET", "/logs", nil)["entries"].([]any) {
		if e.(map[string]any)["component"] == "files" {
			t.Fatalf("文件操作不应记进主日志: %v", e)
		}
	}
	if raw, _ := os.ReadFile(logFile); !strings.Contains(string(raw), "上传完成") || !strings.Contains(string(raw), "machine="+id) {
		t.Fatal("files.log 里没有记录")
	}

	// 有传输刚结束时，自动更新要等用户确认。
	if h.api.RestartBlocker() == "" {
		t.Fatal("刚有文件传输，不应直接重启")
	}

	// 到主机的连接断开：会话结束并说明原因，之后的操作得到明确的错误。
	sshd.DropConns()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var cur map[string]any
		for _, s := range h.must("GET", "/sessions", nil)["sessions"].([]any) {
			if s.(map[string]any)["id"] == sid {
				cur = s.(map[string]any)
			}
		}
		if cur != nil && cur["exited"] == true {
			if cur["exitError"] == "" {
				t.Fatalf("断开应带原因: %v", cur)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("连接断开后会话没有结束: %v", cur)
		}
		time.Sleep(50 * time.Millisecond)
	}
	h.expect("GET", base0+"/list", nil, 404, "SESSION_GONE")
	h.must("DELETE", "/sessions/"+sid, nil)
	// 文件会话的中断也记在文件日志里，带机器。
	text = ""
	for _, e := range h.must("GET", "/logs?source=files&machine="+id, nil)["entries"].([]any) {
		text += e.(map[string]any)["msg"].(string) + "\n"
	}
	if !strings.Contains(text, "会话中断") || !strings.Contains(text, "overwrite=true") {
		t.Fatalf("文件日志里少了会话中断或覆盖上传的记录:\n%s", text)
	}
}
