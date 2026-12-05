package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/term"
)

// 命令行里的文件：ls 和 cp。它们经管理接口开文件会话、建复制任务、显示进度，走的是
// 界面用的同一套机制。约定见 docs/命令行与文件管理方案.md 第 4.9 节。

// place 是命令行里写的一个地方：哪台机器上的哪个路径。
type place struct {
	kind string // local、asset、node
	id   string
	name string
	path string
}

func (p place) same(o place) bool { return p.kind == o.kind && p.id == o.id }

// open 是打开这台机器的文件会话时的请求体。
func (p place) open() obj {
	switch p.kind {
	case "asset":
		return obj{"assetId": p.id}
	case "node":
		return obj{"node": p.id}
	}
	return obj{"local": true}
}

// from 是它作为复制任务的来源时的标识。
func (p place) from() string {
	switch p.kind {
	case "asset":
		return "asset:" + p.id
	case "node":
		return "node:" + p.id
	}
	return "local"
}

func (p place) String() string {
	if p.kind == "local" {
		return p.path
	}
	return p.name + ":" + p.path
}

// splitPlace 把"机器:路径"拆开。没有机器的是本机路径。
func splitPlace(arg string) (machine, path string, local bool) {
	i := strings.Index(arg, ":")
	switch {
	case i <= 0, strings.ContainsAny(arg[:i], `/\`), arg[0] == '.' || arg[0] == '~':
		return "", arg, true
	case i == 1 && (len(arg) == 2 || arg[2] == '\\' || arg[2] == '/') && runtime.GOOS == "windows":
		return "", arg, true // C:\Users\...
	}
	return arg[:i], arg[i+1:], false
}

// localPath 把本机路径变成文件接口用的写法：绝对路径，正斜杠；Windows 上是 /C:/Users/...。
func localPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		return "/" + filepath.ToSlash(abs), nil
	}
	return abs, nil
}

// machines 是能写在命令行里的机器：资产和别的 Agent。用到时才取。
type machines struct {
	c      *cli
	loaded bool
	assets []obj
	nodes  []obj
}

func (m *machines) load() error {
	if m.loaded {
		return nil
	}
	var a, n obj
	if err := m.c.call("GET", "/assets", nil, &a); err != nil {
		return err
	}
	if err := m.c.call("GET", "/nodes", nil, &n); err != nil {
		return err
	}
	m.assets, m.nodes, m.loaded = list(a, "assets"), list(n, "nodes"), true
	return nil
}

// resolve 认出命令行里的一个参数说的是哪里。
func (m *machines) resolve(arg string) (place, error) {
	name, path, local := splitPlace(arg)
	if !local && (name == "local" || name == "本机") {
		local = true
	}
	if local {
		abs, err := localPath(path)
		return place{kind: "local", name: "本机", path: abs}, err
	}
	if err := m.load(); err != nil {
		return place{}, err
	}
	var found []place
	match := func(exact bool) {
		add := func(kind string, it obj) {
			id := str(it, "id")
			if (exact && (id == name || str(it, "name") == name)) || (!exact && strings.HasPrefix(id, name)) {
				found = append(found, place{kind: kind, id: id, name: str(it, "name"), path: path})
			}
		}
		for _, a := range m.assets {
			add("asset", a)
		}
		for _, n := range m.nodes {
			if truthy(n, "self") {
				// 这台 Agent 自己：就是本机。
				if id := str(n, "id"); exact && (id == name || str(n, "name") == name) {
					found = append(found, place{kind: "local", name: "本机", path: path})
				}
				continue
			}
			add("node", n)
		}
	}
	if match(true); len(found) == 0 {
		match(false)
	}
	switch len(found) {
	case 0:
		return place{}, fmt.Errorf("没有叫“%s”的资产或 Agent（本机的路径不用写机器；路径里有冒号时写成 ./%s）", name, arg)
	case 1:
		// 写的是这台 Agent 自己的名称时也到这里：路径相对它的主目录，不相对当前目录。
		return found[0], nil
	}
	var names []string
	for _, p := range found {
		kind := "资产"
		if p.kind == "node" {
			kind = "Agent"
		}
		names = append(names, fmt.Sprintf("%s %s（%s）", kind, p.name, p.id))
	}
	return place{}, fmt.Errorf("“%s”对应不止一台机器，改用 ID：%s", name, strings.Join(names, "，"))
}

// stdin 整个命令共用一个：确认指纹、处理同名文件都从这里读。
var stdinReader = bufio.NewReader(os.Stdin)

func ask(prompt string) string {
	fmt.Fprint(os.Stderr, prompt)
	line, _ := stdinReader.ReadString('\n')
	return strings.TrimSpace(line)
}

// openFiles 打开一台机器的文件会话，返回会话 ID。主机第一次连接时让用户确认指纹。
func (c *cli) openFiles(p place) (string, error) {
	body := p.open()
	for attempt := 0; ; attempt++ {
		var out obj
		err := c.call("POST", "/files", body, &out)
		if err == nil {
			return str(sub(out, "session"), "id"), nil
		}
		var ae *apiErr
		if !errors.As(err, &ae) || ae.Code != "HOST_KEY_UNKNOWN" || attempt > 0 {
			return "", fmt.Errorf("打不开 %s 的文件：%w", p.name, err)
		}
		fp, _ := ae.Extra["fingerprint"].(string)
		if c.acceptKey != "" {
			if c.acceptKey != fp {
				return "", fmt.Errorf("%s 出示的主机指纹是 %s，和 -accept-hostkey 给的不一样", p.name, fp)
			}
		} else {
			via, _ := ae.Extra["pathName"].(string)
			fmt.Fprintf(os.Stderr, "第一次连接 %s（%s）。它的主机指纹是:\n  %s\n", p.name, via, fp)
			if a := strings.ToLower(ask("确认是这台主机吗？输入 yes 继续: ")); a != "yes" && a != "y" {
				return "", errors.New("没有确认主机指纹。也可以用 -accept-hostkey <指纹> 直接给出")
			}
		}
		body["acceptHostKey"] = fp
		if path, _ := ae.Extra["path"].(string); path != "" {
			body["path"] = path
		}
	}
}

func (c *cli) closeFiles(sid string) {
	if sid != "" {
		c.call("DELETE", "/sessions/"+url.PathEscape(sid), nil, nil)
	}
}

// statAt 查一个路径。返回规范的绝对路径和它的属性。
func (c *cli) statAt(sid, path string) (string, obj, error) {
	var out obj
	if err := c.call("GET", "/files/"+sid+"/slots/0/stat?path="+url.QueryEscape(path), nil, &out); err != nil {
		return "", nil, err
	}
	return str(out, "path"), sub(out, "entry"), nil
}

func isDir(e obj) bool { return str(e, "type") == "dir" || truthy(e, "targetDir") }

// ---- ls ----

func cmdLs(c *cli, args []string) error {
	if len(args) > 1 {
		return usageError("写法是 ls [<机器>:]<路径>")
	}
	arg := "."
	if len(args) == 1 {
		arg = args[0]
	}
	p, err := (&machines{c: c}).resolve(arg)
	if err != nil {
		return err
	}
	sid, err := c.openFiles(p)
	if err != nil {
		return err
	}
	defer c.closeFiles(sid)
	full, entry, err := c.statAt(sid, p.path)
	if err != nil {
		return err
	}
	out := obj{"path": full, "entries": []any{entry}}
	if isDir(entry) {
		if err := c.call("GET", "/files/"+sid+"/slots/0/list?path="+url.QueryEscape(full), nil, &out); err != nil {
			return err
		}
	}
	if c.emit(out) {
		return nil
	}
	tw := c.table()
	for _, e := range list(out, "entries") {
		name := str(e, "name")
		switch {
		case str(e, "type") == "dir":
			name += "/"
		case str(e, "type") == "link":
			name += " -> " + str(e, "target")
		}
		size, _ := e["size"].(float64)
		mtime, _ := e["mtime"].(float64)
		mode, _ := e["mode"].(float64)
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", modeText(str(e, "type"), uint32(mode)), sizeText(int64(size)), time.UnixMilli(int64(mtime)).Format("2006-01-02 15:04"), name)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if truthy(out, "truncated") {
		fmt.Fprintln(c.errw, "这个目录里的项太多，只列出了前一部分")
	}
	return nil
}

func modeText(typ string, mode uint32) string {
	b := []byte("-rwxrwxrwx")
	switch typ {
	case "dir":
		b[0] = 'd'
	case "link":
		b[0] = 'l'
	case "other":
		b[0] = '?'
	}
	for i := 0; i < 9; i++ {
		if mode&(1<<(8-i)) == 0 {
			b[i+1] = '-'
		}
	}
	return string(b)
}

func sizeText(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	v, units := float64(n)/unit, []string{"KB", "MB", "GB", "TB"}
	i := 0
	for ; v >= unit && i < len(units)-1; i++ {
		v /= unit
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

// ---- cp ----

// cpGiveUp 是这些错误码出现时不再重试：等也没用，要用户先去处理。
var cpGiveUp = map[string]bool{
	"REMOTE_SHELL_DISABLED": true, "LOCAL_SHELL_DISABLED": true, "FILE_PEER_HOSTKEY": true, "HOST_KEY_MISMATCH": true,
	"HOST_KEY_UNKNOWN": true, "AUTH_FAILED": true, "VAULT_LOCKED": true, "NOT_FOUND": true, "FILE_NO_SFTP": true, "FILE_JOB_GONE": true,
}

func cmdCp(c *cli, args []string) error {
	if len(args) < 2 {
		return usageError("写法是 cp [-r] [-f|-n] <源>... <目的目录>")
	}
	if c.force && c.noClobber {
		return usageError("-f 和 -n 只能用一个")
	}
	m := &machines{c: c}
	dst, err := m.resolve(args[len(args)-1])
	if err != nil {
		return err
	}
	var srcs []place
	for _, a := range args[:len(args)-1] {
		p, err := m.resolve(a)
		if err != nil {
			return err
		}
		if len(srcs) > 0 && !p.same(srcs[0]) {
			return errors.New("几个源要在同一台机器上。不同机器上的分几次复制")
		}
		srcs = append(srcs, p)
	}

	// 先看源：都在不在，是不是目录。主机第一次连接时在这里确认指纹。
	ssid, err := c.openFiles(srcs[0])
	if err != nil {
		return err
	}
	closeSrc := func() { c.closeFiles(ssid); ssid = "" }
	defer func() { closeSrc() }()
	var sources []string
	for _, s := range srcs {
		full, entry, err := c.statAt(ssid, s.path)
		if err != nil {
			return fmt.Errorf("%s：%w", s, err)
		}
		if str(entry, "type") == "dir" && !c.recursive {
			return fmt.Errorf("%s 是目录，要加 -r", s)
		}
		sources = append(sources, full)
	}

	// 目的地：同一台机器就用同一个文件会话。
	dsid := ssid
	if !dst.same(srcs[0]) {
		closeSrc()
		if dsid, err = c.openFiles(dst); err != nil {
			return err
		}
	} else {
		ssid = "" // 交给下面关
	}
	defer func() { c.closeFiles(dsid) }()
	dest, entry, err := c.statAt(dsid, dst.path)
	if err != nil {
		return fmt.Errorf("目的地 %s：%w", dst, err)
	}
	if !isDir(entry) {
		return fmt.Errorf("目的地 %s 不是目录。cp 把源放进一个已有的目录里，不改名", dst)
	}

	policy := "ask"
	switch {
	case c.force:
		policy = "overwrite"
	case c.noClobber:
		policy = "skip"
	}
	req := obj{"kind": "copy", "sources": sources, "dest": dest, "policy": policy}
	if !dst.same(srcs[0]) {
		req["from"] = srcs[0].from()
	}
	jid, err := c.createJob(dsid, req)
	if err != nil {
		return err
	}

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	defer signal.Stop(sigs)
	act := func(body obj) error {
		return c.call("PATCH", "/files/"+dsid+"/jobs/"+url.PathEscape(jid), body, nil)
	}
	tty := !c.asJSON && term.IsTerminal(int(os.Stdout.Fd()))
	clear := func() {
		if tty {
			fmt.Fprint(c.out, "\r\033[K")
		}
	}
	began := time.Now()
	giveUp := func(why string) error {
		clear()
		act(obj{"action": "cancel"})
		c.waitJob(dsid, jid, 5*time.Second)
		return errors.New(why + "。已取消，没传完的临时文件已清掉")
	}
	retries, lastBytes := 0, float64(-1)
	for {
		select {
		case <-sigs:
			return giveUp("被中断")
		case <-time.After(400 * time.Millisecond):
		}
		cur, err := c.findJob(dsid, jid)
		if err != nil {
			// 目的地的文件会话没了（到它的连接断了）：重新打开一个，把任务接回来。
			var ae *apiErr
			if !errors.As(err, &ae) || retries >= 8 || cpGiveUp[ae.Code] {
				return fmt.Errorf("到 %s 的连接中断，没能接上：%w。任务留着，可以在界面上打开 %s 的文件后继续", dst.name, err, dst.name)
			}
			retries++
			clear()
			fmt.Fprintf(c.errw, "到 %s 的连接中断，正在重新连接（第 %d 次）…\n", dst.name, retries)
			time.Sleep(time.Duration(retries) * time.Second)
			c.closeFiles(dsid)
			if sid, oerr := c.openFiles(dst); oerr == nil {
				dsid = sid
			}
			continue
		}
		if cur == nil {
			return errors.New("任务不见了（可能被别处移除了）")
		}
		if b, _ := cur["bytesDone"].(float64); b > lastBytes {
			if lastBytes >= 0 {
				retries = 0
			}
			lastBytes = b
		}
		switch str(cur, "state") {
		case "running", "paused":
			if tty {
				fmt.Fprint(c.out, "\r"+progressLine(cur)+"\033[K")
			}
		case "conflict":
			clear()
			choice, err := askConflict(cur)
			if err != nil {
				return giveUp(err.Error())
			}
			conflicts := list(cur, "conflicts")
			if len(conflicts) == 0 {
				continue
			}
			if err := act(obj{"action": "resolve", "rel": str(conflicts[0], "rel"), "choice": choice, "all": true}); err != nil {
				return giveUp(err.Error())
			}
		case "interrupted":
			if retries >= 8 {
				return giveUp("连接反复中断：" + str(cur, "message"))
			}
			retries++
			clear()
			fmt.Fprintf(c.errw, "%s，正在接着传（第 %d 次）…\n", cmpStr(str(cur, "message"), "传输中断"), retries)
			time.Sleep(time.Duration(retries) * time.Second)
			if err := act(obj{"action": "resume"}); err != nil {
				var ae *apiErr
				if errors.As(err, &ae) && cpGiveUp[ae.Code] {
					return giveUp(err.Error())
				}
			}
		case "done", "failed", "canceled":
			clear()
			if c.asJSON {
				c.emit(cur)
			}
			// 失败的任务会留在列表里等重试；命令行这里不留。
			c.call("DELETE", "/files/"+dsid+"/jobs/"+url.PathEscape(jid), nil, nil)
			return cpResult(c, cur, time.Since(began))
		}
	}
}

// createJob 建任务，返回它的 ID。文件会话偶尔会在这一刻没有回应：确认任务确实没建成
// 之后再发一次，免得建出两个。
func (c *cli) createJob(sid string, req obj) (string, error) {
	have := map[string]bool{}
	var before obj
	if err := c.call("GET", "/files/"+sid+"/jobs", nil, &before); err == nil {
		for _, j := range list(before, "jobs") {
			have[str(j, "id")] = true
		}
	}
	for attempt := 0; ; attempt++ {
		var created obj
		err := c.call("POST", "/files/"+sid+"/jobs", req, &created)
		if err == nil {
			return str(sub(created, "job"), "id"), nil
		}
		var ae *apiErr
		if !errors.As(err, &ae) || ae.Code != "FILE_DISCONNECTED" || attempt >= 2 {
			return "", err
		}
		time.Sleep(500 * time.Millisecond)
		var after obj
		if err := c.call("GET", "/files/"+sid+"/jobs", nil, &after); err != nil {
			return "", err
		}
		for _, j := range list(after, "jobs") {
			if id := str(j, "id"); !have[id] {
				return id, nil // 其实建成了，只是应答没送到
			}
		}
	}
}

// findJob 取任务现在的样子。任务不在列表里时返回 nil。
func (c *cli) findJob(sid, jid string) (obj, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out obj
	if err := c.callCtx(ctx, "GET", "/files/"+sid+"/jobs", nil, &out); err != nil {
		return nil, err
	}
	for _, j := range list(out, "jobs") {
		if str(j, "id") == jid {
			return j, nil
		}
	}
	return nil, nil
}

// waitJob 等任务结束（取消要清临时文件，得等它做完）。
func (c *cli) waitJob(sid, jid string, limit time.Duration) {
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		j, err := c.findJob(sid, jid)
		if err != nil || j == nil {
			return
		}
		switch str(j, "state") {
		case "done", "failed", "canceled":
			c.call("DELETE", "/files/"+sid+"/jobs/"+url.PathEscape(jid), nil, nil)
			return
		}
	}
}

func num(m obj, k string) int64 { v, _ := m[k].(float64); return int64(v) }

func progressLine(j obj) string {
	if truthy(j, "scanning") {
		return fmt.Sprintf("正在数文件… 已找到 %d 个，%s", num(j, "filesTotal"), sizeText(num(j, "bytesTotal")))
	}
	line := fmt.Sprintf("%d/%d 个文件  %s / %s", num(j, "filesDone"), num(j, "filesTotal"), sizeText(num(j, "bytesDone")), sizeText(num(j, "bytesTotal")))
	if total := num(j, "bytesTotal"); total > 0 {
		line += fmt.Sprintf("  %d%%", num(j, "bytesDone")*100/total)
	}
	if sp := num(j, "speed"); sp > 0 && str(j, "state") == "running" {
		line += "  " + sizeText(sp) + "/s"
	}
	if str(j, "state") == "paused" {
		line += "  已暂停（在界面上被暂停了）"
	}
	return line
}

// askConflict 问用户同名的文件怎么办。一次决定全部。
func askConflict(j obj) (string, error) {
	n := num(j, "conflictCount")
	fmt.Fprintf(os.Stderr, "目的地已经有 %d 个同名的文件:\n", n)
	for i, cf := range list(j, "conflicts") {
		if i == 5 {
			fmt.Fprintf(os.Stderr, "  … 还有 %d 个\n", n-5)
			break
		}
		fmt.Fprintf(os.Stderr, "  %s\n", str(cf, "rel"))
	}
	for {
		switch strings.ToLower(ask("覆盖(o)、跳过(s)、另起名字(r)，还是取消(c)？ ")) {
		case "o":
			return "overwrite", nil
		case "s":
			return "skip", nil
		case "r":
			return "rename", nil
		case "c", "":
			return "", errors.New("有同名的文件，没有选择怎么处理（可以加 -f 覆盖或 -n 跳过）")
		}
	}
}

func cpResult(c *cli, j obj, took time.Duration) error {
	done, skipped, failed := num(j, "filesDone"), num(j, "filesSkipped"), num(j, "filesFailed")
	summary := fmt.Sprintf("%d 个文件，%s，用时 %s", done, sizeText(num(j, "bytesDone")), took.Round(100*time.Millisecond))
	if skipped > 0 {
		summary += fmt.Sprintf("；跳过 %d 个同名的", skipped)
	}
	switch str(j, "state") {
	case "done":
		if !c.asJSON {
			fmt.Fprintln(c.out, "已复制", summary)
		}
		return nil
	case "canceled":
		return errors.New("任务被取消了")
	}
	for _, f := range list(j, "failures") {
		fmt.Fprintf(c.errw, "  %s：%s\n", str(f, "path"), str(f, "message"))
	}
	return fmt.Errorf("有 %d 个文件没传成（传成了 %s）", failed, summary)
}
