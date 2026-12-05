package webapi

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"net/url"

	"golang.org/x/crypto/ssh"

	"github.com/xuebkgithub/webssh/internal/files"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/vault/vaulttest"
)

// waitJob 等任务走到 want 里的某个状态。
func (h *harness) waitJob(sid, job string, want ...string) map[string]any {
	h.t.Helper()
	var last map[string]any
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(30 * time.Millisecond) {
		for _, j := range h.must("GET", "/files/"+sid+"/jobs", nil)["jobs"].([]any) {
			if m := j.(map[string]any); m["id"] == job {
				last = m
				for _, w := range want {
					if m["state"] == w {
						return m
					}
				}
			}
		}
	}
	h.t.Fatalf("任务没有走到 %v：%v", want, last)
	return nil
}

func (h *harness) fileLogText(machine string) string {
	text := ""
	for _, e := range h.must("GET", "/logs?source=files&machine="+machine, nil)["entries"].([]any) {
		text += e.(map[string]any)["msg"].(string) + "\n"
	}
	return text
}

// 传输任务：目录递归复制、同名的几种处理、接着没传完的传、上传任务的记账、打包下载。
func TestFileJobs(t *testing.T) {
	base := vaulttest.LocalServer(t)
	const password = "master password 任务"
	email := vaulttest.Register(t, base, password)
	fileLogs, _ := logx.Open(filepath.Join(t.TempDir(), "files.log"), nil)
	t.Cleanup(fileLogs.Close)
	mainLogs, _ := logx.Open("", nil)
	h := newHarnessWithLogs(t, mainLogs)
	h.api.SetFileLogs(fileLogs)
	h.must("POST", "/setup", map[string]any{"serverUrl": base, "email": email})
	h.must("POST", "/login", map[string]any{"password": password})
	id, sshd, home := fileHost(t, h, "任务机", true)
	fp := ssh.FingerprintSHA256(sshd.HostKey.PublicKey())
	open := func() string {
		t.Helper()
		return h.must("POST", "/files", map[string]any{"assetId": id, "acceptHostKey": fp})["session"].(map[string]any)["id"].(string)
	}
	enc := url.QueryEscape
	sid := open()
	jobs := "/files/" + sid + "/jobs"
	p := func(parts ...string) string { return filepath.Join(append([]string{home}, parts...)...) }
	read := func(parts ...string) string {
		b, err := os.ReadFile(p(parts...))
		if err != nil {
			return "<" + err.Error() + ">"
		}
		return string(b)
	}

	// 一棵目录树：文件、子目录、一个大一点的文件、软链接。
	big := make([]byte, 5<<20)
	rand.Read(big)
	os.MkdirAll(p("src", "sub", "深"), 0o750)
	os.WriteFile(p("src", "a.txt"), []byte("aaa"), 0o640)
	os.WriteFile(p("src", "sub", "big.bin"), big, 0o600)
	os.WriteFile(p("src", "sub", "深", "c.txt"), []byte("ccc"), 0o644)
	os.Symlink("a.txt", p("src", "ln"))
	old := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	os.Chtimes(p("src", "a.txt"), old, old)
	os.Mkdir(p("out"), 0o755)

	create := func(body map[string]any) string {
		t.Helper()
		return h.must("POST", jobs, body)["job"].(map[string]any)["id"].(string)
	}
	// 递归复制。
	j1 := create(map[string]any{"kind": "copy", "sources": []string{p("src")}, "dest": p("out")})
	done := h.waitJob(sid, j1, "done", "failed", "conflict")
	if done["state"] != "done" || done["filesTotal"] != float64(4) || done["filesDone"] != float64(4) || done["bytesDone"] != float64(len(big)+6) {
		t.Fatalf("复制任务的结果不对: %v", done)
	}
	if read("out", "src", "a.txt") != "aaa" || read("out", "src", "sub", "深", "c.txt") != "ccc" || !bytes.Equal([]byte(read("out", "src", "sub", "big.bin")), big) {
		t.Fatal("复制出来的内容不对")
	}
	if tgt, _ := os.Readlink(p("out", "src", "ln")); tgt != "a.txt" {
		t.Fatalf("软链接应该照原样重建: %q", tgt)
	}
	if fi, _ := os.Stat(p("out", "src", "a.txt")); fi.Mode().Perm() != 0o640 || !fi.ModTime().Equal(old) {
		t.Fatalf("权限和修改时间应该保留: %v %v", fi.Mode(), fi.ModTime())
	}
	if fi, _ := os.Stat(p("out", "src", "sub")); fi.Mode().Perm() != 0o750 {
		t.Fatalf("目录的权限应该保留: %v", fi.Mode())
	}
	if m, _ := filepath.Glob(p("out", "src", "sub", "*"+files.PartSuffix)); len(m) != 0 {
		t.Fatalf("传完后不应留下临时文件: %v", m)
	}
	// 完成的任务不留在盘上。
	jobsDir := h.api.cfg.Path("jobs")
	if m, _ := filepath.Glob(filepath.Join(jobsDir, "*")); len(m) != 0 {
		t.Fatalf("完成的任务不应留在盘上: %v", m)
	}

	// 不能复制到自己里面；目的地得是目录。
	h.expect("POST", jobs, map[string]any{"kind": "copy", "sources": []string{p("src")}, "dest": p("src", "sub")}, 400, "FILE_INTO_ITSELF")
	h.expect("POST", jobs, map[string]any{"kind": "copy", "sources": []string{p("src")}, "dest": p("src", "a.txt")}, 400, "FILE_NOT_DIR")
	h.expect("POST", jobs, map[string]any{"kind": "copy", "sources": []string{p("src")}, "dest": p("nope")}, 404, "FILE_NOT_FOUND")

	// 同名：默认先问。其余的照常传完，剩下同名的等决定。
	os.WriteFile(p("out", "src", "a.txt"), []byte("旧的"), 0o644)
	os.Remove(p("out", "src", "sub", "深", "c.txt"))
	j2 := create(map[string]any{"kind": "copy", "sources": []string{p("src")}, "dest": p("out")})
	st := h.waitJob(sid, j2, "conflict", "done", "failed")
	if st["state"] != "conflict" || st["conflictCount"] != float64(3) || read("out", "src", "sub", "深", "c.txt") != "ccc" {
		t.Fatalf("同名的应该等用户决定，别的照常传: %v", st)
	}
	if read("out", "src", "a.txt") != "旧的" {
		t.Fatal("没决定之前不应动同名的文件")
	}
	// 单独跳过一个，其余的全部覆盖。
	h.must("PATCH", jobs+"/"+j2, map[string]any{"action": "resolve", "rel": "src/sub/big.bin", "choice": "skip"})
	st = h.waitJob(sid, j2, "conflict")
	if st["conflictCount"] != float64(2) {
		t.Fatalf("决定了一个之后应该还剩两个: %v", st)
	}
	h.must("PATCH", jobs+"/"+j2, map[string]any{"action": "resolve", "all": true, "choice": "overwrite"})
	st = h.waitJob(sid, j2, "done", "failed")
	if st["state"] != "done" || st["filesSkipped"] != float64(1) || read("out", "src", "a.txt") != "aaa" {
		t.Fatalf("覆盖之后: %v", st)
	}

	// 另起名字；复制到原地也是另起名字。
	j3 := create(map[string]any{"kind": "copy", "sources": []string{p("src", "a.txt")}, "dest": p("out", "src"), "policy": "rename"})
	h.waitJob(sid, j3, "done")
	j4 := create(map[string]any{"kind": "copy", "sources": []string{p("src", "a.txt"), p("src", "sub")}, "dest": p("src")})
	st = h.waitJob(sid, j4, "done", "failed", "conflict")
	if read("out", "src", "a (1).txt") != "aaa" || read("src", "a (1).txt") != "aaa" || read("src", "a.txt") != "aaa" {
		t.Fatalf("另起名字: %v", st)
	}
	// 跳过。
	os.WriteFile(p("out", "src", "a.txt"), []byte("留着"), 0o644)
	j5 := create(map[string]any{"kind": "copy", "sources": []string{p("src", "a.txt")}, "dest": p("out", "src"), "policy": "skip"})
	if st = h.waitJob(sid, j5, "done"); st["filesSkipped"] != float64(1) || read("out", "src", "a.txt") != "留着" {
		t.Fatalf("跳过: %v", st)
	}
	// 来源读不了：记成失败，别的照传；任务留着可以重试。
	os.WriteFile(p("src", "secret"), []byte("x"), 0o000)
	os.Mkdir(p("out2"), 0o755)
	j6 := create(map[string]any{"kind": "copy", "sources": []string{p("src", "secret"), p("src", "a.txt")}, "dest": p("out2")})
	st = h.waitJob(sid, j6, "failed", "done")
	if os.Getuid() != 0 {
		if st["state"] != "failed" || st["filesFailed"] != float64(1) || read("out2", "a.txt") != "aaa" || len(st["failures"].([]any)) != 1 {
			t.Fatalf("读不了的文件: %v", st)
		}
		os.Chmod(p("src", "secret"), 0o600)
		h.must("PATCH", jobs+"/"+j6, map[string]any{"action": "retry"})
		if st = h.waitJob(sid, j6, "done"); st["filesDone"] != float64(2) || read("out2", "secret") != "x" {
			t.Fatalf("重试之后: %v", st)
		}
	}
	// 从列表里拿掉。
	h.must("DELETE", jobs+"/"+j1, nil)
	h.expect("PATCH", jobs+"/"+j1, map[string]any{"action": "pause"}, 404, "FILE_JOB_GONE")

	// ---- 上传任务：浏览器送数据，这边记账 ----
	os.Mkdir(p("up"), 0o755)
	data := make([]byte, 600<<10)
	rand.Read(data)
	u1 := create(map[string]any{"kind": "upload", "name": "照片", "dest": p("up"), "filesTotal": 2, "bytesTotal": len(data) + 3})
	slot := "/files/" + sid + "/slots/0"
	put := func(sess, job, name string, offset int, chunk []byte, total int, mtime int64) (int, map[string]any) {
		code, _, body := h.raw("PUT", fmt.Sprintf("/files/%s/slots/0/upload?path=%s&offset=%d&total=%d&mtime=%d&job=%s", sess, enc(p("up", name)), offset, total, mtime, job), chunk)
		var out map[string]any
		json.Unmarshal(body, &out)
		return code, out
	}
	const mt = int64(1700000000000)
	if code, out := put(sid, u1, "big.bin", 0, data[:200<<10], len(data), mt); code != 200 || out["size"] != float64(200<<10) {
		t.Fatalf("第一段: %d %v", code, out)
	}
	// 临时文件比确认写下的长（并发写出错时会这样）：续传的位置以任务记的为准。
	f, _ := os.OpenFile(p("up", "big.bin"+files.PartSuffix), os.O_WRONLY|os.O_APPEND, 0)
	f.Write(make([]byte, 5000))
	f.Close()
	probe := func(sess, job string, size int, mtime int64) map[string]any {
		return h.must("GET", fmt.Sprintf("/files/%s/slots/0/upload?path=%s&job=%s&size=%d&mtime=%d", sess, enc(p("up", "big.bin")), job, size, mtime), nil)
	}
	if pr := probe(sid, u1, len(data), mt); pr["partSize"] != float64(200<<10) || pr["done"] == true {
		t.Fatalf("查询进度应以任务记的为准: %v", pr)
	}
	// 来源变了（大小或修改时间不同）：不能接着传。
	if pr := probe(sid, u1, len(data), mt+1); pr["partSize"] != float64(0) {
		t.Fatalf("来源变了应该从头传: %v", pr)
	}
	if code, out := put(sid, u1, "big.bin", 200<<10, data[200<<10:], len(data), mt+1); code != 409 || out["code"] != "FILE_OFFSET" || out["partSize"] != float64(0) {
		t.Fatalf("来源变了却要接着传: %d %v", code, out)
	}
	if code, out := put(sid, u1, "big.bin", 205000, data[205000:], len(data), mt); code != 409 || out["partSize"] != float64(200<<10) {
		t.Fatalf("位置对不上: %d %v", code, out)
	}
	if code, out := put(sid, "nope", "big.bin", 0, data, len(data), mt); code != 409 || out["code"] != "FILE_JOB_GONE" {
		t.Fatalf("没有的任务: %d %v", code, out)
	}
	view := h.waitJob(sid, u1, "running")
	if view["bytesDone"] != float64(200<<10) || view["filesDone"] != float64(0) {
		t.Fatalf("上传任务的进度: %v", view)
	}

	// 到主机的连接断了：文件会话结束。再打开这条资产的文件，任务被接回来，显示已中断。
	sshd.DropConns()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		gone := false
		for _, s := range h.must("GET", "/sessions", nil)["sessions"].([]any) {
			if m := s.(map[string]any); m["id"] == sid && m["exited"] == true {
				gone = true
			}
		}
		if gone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("连接断开后会话没有结束")
		}
	}
	time.Sleep(300 * time.Millisecond)
	sid2 := open()
	jobs2 := "/files/" + sid2 + "/jobs"
	view = h.waitJob(sid2, u1, "interrupted")
	if view["kind"] != "upload" || view["name"] != "照片" || view["bytesDone"] != float64(200<<10) || view["filesTotal"] != float64(2) {
		t.Fatalf("接回来的上传任务: %v", view)
	}
	// 同一条资产同时开着第二个文件会话：不抢别人管着的任务。
	sid3 := open()
	if n := len(h.must("GET", "/files/"+sid3+"/jobs", nil)["jobs"].([]any)); n != 0 {
		t.Fatalf("还有文件会话管着的任务不应被别的会话接走: %d", n)
	}
	h.must("DELETE", "/sessions/"+sid3, nil)
	// 继续：从确认写下的位置接着传完，再传第二个文件，然后报告结束。
	h.must("PATCH", jobs2+"/"+u1, map[string]any{"action": "resume", "filesTotal": 2, "bytesTotal": len(data) + 3})
	if pr := probe(sid2, u1, len(data), mt); pr["partSize"] != float64(200<<10) {
		t.Fatalf("接回来之后的进度: %v", pr)
	}
	if code, out := put(sid2, u1, "big.bin", 200<<10, data[200<<10:], len(data), mt); code != 200 || out["done"] != true {
		t.Fatalf("接着传完: %d %v", code, out)
	}
	if !bytes.Equal([]byte(read("up", "big.bin")), data) {
		t.Fatal("续传之后的内容和原文件不一样")
	}
	if pr := probe(sid2, u1, len(data), mt); pr["done"] != true {
		t.Fatalf("传完的文件应该查得到: %v", pr)
	}
	if code, out := put(sid2, u1, "s.txt", 0, []byte("sss"), 3, mt); code != 200 || out["done"] != true {
		t.Fatalf("第二个文件: %d %v", code, out)
	}
	h.must("PATCH", jobs2+"/"+u1, map[string]any{"action": "finish", "filesSkipped": 0})
	if view = h.waitJob(sid2, u1, "done", "failed"); view["state"] != "done" || view["filesDone"] != float64(2) || view["bytesDone"] != float64(len(data)+3) {
		t.Fatalf("上传任务结束: %v", view)
	}
	if m, _ := filepath.Glob(filepath.Join(jobsDir, "*")); len(m) != 0 {
		t.Fatalf("结束的任务不应留在盘上: %v", m)
	}
	// 取消上传任务：传了一半的清掉。
	u2 := create2(h, jobs2, map[string]any{"kind": "upload", "name": "x", "dest": p("up"), "filesTotal": 1, "bytesTotal": 10})
	put(sid2, u2, "half.bin", 0, []byte("12345"), 10, mt)
	if _, err := os.Stat(p("up", "half.bin"+files.PartSuffix)); err != nil {
		t.Fatal("传到一半应该有临时文件")
	}
	h.must("PATCH", jobs2+"/"+u2, map[string]any{"action": "cancel"})
	h.waitJob(sid2, u2, "canceled")
	if _, err := os.Stat(p("up", "half.bin"+files.PartSuffix)); err == nil {
		t.Fatal("取消后临时文件应该清掉")
	}

	// ---- 复制任务接着传：盘上留着一个没完成的任务和它传了一半的文件 ----
	h.must("DELETE", "/sessions/"+sid2, nil)
	os.Mkdir(p("out3"), 0o755)
	fi, _ := os.Stat(p("src", "sub", "big.bin"))
	half := int64(3 << 20)
	os.WriteFile(p("out3", "big.bin"+files.PartSuffix), big[:half+777], 0o600) // 比确认的多出一截没确认的
	os.WriteFile(p("out3", "c.txt"), []byte("已经传完的，不该再动"), 0o644)
	os.MkdirAll(jobsDir, 0o700)
	jf, _ := json.Marshal(map[string]any{
		"id": "resumeme", "kind": "copy", "name": "续传", "key": id, "owner": "dead", "state": "running", "policy": "ask",
		"sources": []string{p("src", "sub", "big.bin"), p("src", "sub", "深", "c.txt")}, "dest": p("out3"),
		"parts": map[string]any{p("out3", "big.bin"): map[string]any{"size": fi.Size(), "mtime": fi.ModTime().Unix() * 1000, "safe": half}},
	})
	os.WriteFile(filepath.Join(jobsDir, "resumeme.json"), jf, 0o600)
	os.WriteFile(filepath.Join(jobsDir, "resumeme.done"), []byte(`{"r":"c.txt","s":3}`+"\n"), 0o600)
	// 另起名字的任务：名字上次已经挑好，接着传还得用它。
	os.Mkdir(p("out4"), 0o755)
	os.WriteFile(p("out4", "big.bin"), []byte("原来就有的"), 0o644)
	os.WriteFile(p("out4", "big (1).bin"+files.PartSuffix), big[:half], 0o600)
	jf, _ = json.Marshal(map[string]any{
		"id": "renameme", "kind": "copy", "name": "改名续传", "key": id, "owner": "dead", "state": "running", "policy": "rename",
		"sources": []string{p("src", "sub", "big.bin")}, "dest": p("out4"),
		"renamed": map[string]string{"big.bin": p("out4", "big (1).bin")},
		"parts":   map[string]any{p("out4", "big (1).bin"): map[string]any{"size": fi.Size(), "mtime": fi.ModTime().Unix() * 1000, "safe": half}},
	})
	os.WriteFile(filepath.Join(jobsDir, "renameme.json"), jf, 0o600)
	// 别的资产的任务不该被接走。
	os.WriteFile(filepath.Join(jobsDir, "other.json"), []byte(`{"id":"other","kind":"copy","key":"别的资产","owner":"dead","state":"running","dest":"/"}`), 0o600)
	sid4 := open()
	jobs4 := "/files/" + sid4 + "/jobs"
	if all := h.must("GET", jobs4, nil)["jobs"].([]any); len(all) != 2 {
		t.Fatalf("只应接回这条资产的任务: %v", all)
	}
	h.waitJob(sid4, "renameme", "interrupted")
	h.must("PATCH", jobs4+"/renameme", map[string]any{"action": "resume"})
	st = h.waitJob(sid4, "renameme", "done", "failed", "conflict")
	if st["state"] != "done" || !bytes.Equal([]byte(read("out4", "big (1).bin")), big) || read("out4", "big.bin") != "原来就有的" {
		t.Fatalf("改名的任务接着传完: %v", st)
	}
	if ents, _ := os.ReadDir(p("out4")); len(ents) != 2 {
		t.Fatalf("接着传不该再另起一个名字: %v", ents)
	}
	h.waitJob(sid4, "resumeme", "interrupted")
	h.must("PATCH", jobs4+"/resumeme", map[string]any{"action": "resume"})
	st = h.waitJob(sid4, "resumeme", "done", "failed", "conflict")
	if st["state"] != "done" || st["filesDone"] != float64(2) || !bytes.Equal([]byte(read("out3", "big.bin")), big) {
		t.Fatalf("接着传完: %v", st)
	}
	if read("out3", "c.txt") != "已经传完的，不该再动" {
		t.Fatal("已经传完的文件不应再传一遍")
	}
	if _, err := os.Stat(filepath.Join(jobsDir, "other.json")); err != nil {
		t.Fatal("别的资产的任务应该留着")
	}

	// ---- 打包下载 ----
	code, hdr, body := h.raw("GET", "/files/"+sid4+"/slots/0/archive?path="+enc(p("src"))+"&path="+enc(p("up", "s.txt"))+"&name="+enc("打包"), nil)
	if code != 200 || hdr.Get("Content-Type") != "application/zip" || !strings.Contains(hdr.Get("Content-Disposition"), "%E6%89%93%E5%8C%85.zip") {
		t.Fatalf("打包下载: %d %v", code, hdr)
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, zf := range zr.File {
		rc, _ := zf.Open()
		var b bytes.Buffer
		b.ReadFrom(rc)
		rc.Close()
		got[zf.Name] = b.String()
	}
	if got["src/a.txt"] != "aaa" || got["src/sub/深/c.txt"] != "ccc" || got["s.txt"] != "sss" || got["src/ln"] != "a.txt" || !bytes.Equal([]byte(got["src/sub/big.bin"]), big) {
		names := []string{}
		for n := range got {
			names = append(names, n)
		}
		t.Fatalf("包里的内容不对: %v", names)
	}
	if _, ok := got["src/sub/"]; !ok {
		t.Fatal("包里应该有目录项（空目录才留得住）")
	}
	h.expect("GET", "/files/"+sid4+"/slots/0/archive?path="+enc(p("nope")), nil, 404, "FILE_NOT_FOUND")
	if fn := h.must("GET", slot2(sid4)+"/freename?path="+enc(p("src", "a.txt")), nil); fn["path"] != p("src", "a (2).txt") {
		t.Fatalf("找空名字: %v", fn)
	}

	// ---- 日志：任务的开始结束、每个文件、同名的决定，都带机器 ----
	text := h.fileLogText(id)
	for _, want := range []string{"复制任务开始", "复制完成", "任务完成", "跳过同名文件", "同名文件的处理", "choice=overwrite", "复制失败", "任务结束，有文件没有传成",
		"上传任务开始", "接回没完成的任务", "任务继续", "任务已取消", "resumedFrom=3145728", "打包下载 ", "打包下载完成", "job=" + u1} {
		if !strings.Contains(text, want) {
			t.Fatalf("文件日志里少了 %q:\n%s", want, text)
		}
	}
	_ = slot
}

func create2(h *harness, jobs string, body map[string]any) string {
	h.t.Helper()
	return h.must("POST", jobs, body)["job"].(map[string]any)["id"].(string)
}

func slot2(sid string) string { return "/files/" + sid + "/slots/0" }
