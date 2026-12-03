// vaultcheck 是阶段 0 的验证工具：对着 dev.env 里配置的 Vaultwarden 账号
// 执行登录、同步、读写条目和离线解锁，用来和官方客户端的结果做对照。
//
//	vaultcheck [-local] dump <输出文件>     解锁并把全部条目的明文写成 JSON
//	vaultcheck [-local] create              新建一条带自定义字段的测试条目，输出 ID
//	vaultcheck [-local] modify <ID>         修改条目的 host_key、exit_node 和地址
//	vaultcheck [-local] trash <ID>          把条目移入回收站
//	vaultcheck [-local] offline             断网后用缓存解锁，并验证错误主密码被拒绝
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/vault"
)

func loadEnv(path string) map[string]string {
	env := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return env
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			env[k] = strings.Trim(v, `"'`)
		}
	}
	return env
}

func deviceID(path string) string {
	if b, err := os.ReadFile(path); err == nil && len(b) >= 36 {
		return strings.TrimSpace(string(b))
	}
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	id := fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
	os.MkdirAll(filepath.Dir(path), 0o700)
	os.WriteFile(path, []byte(id), 0o600)
	return id
}

type failing struct{}

func (failing) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("模拟断网")
}

func main() {
	envPath := flag.String("env", "dev.env", "环境文件")
	state := flag.String("state", ".vaultcheck", "缓存和设备标识所在目录")
	flag.Parse()
	if flag.NArg() < 1 {
		flag.Usage()
		os.Exit(2)
	}
	env := loadEnv(*envPath)
	cfg := vault.Config{
		ServerURL:  env["WEBSSH_VW_URL"],
		Email:      env["WEBSSH_VW_EMAIL"],
		CachePath:  filepath.Join(*state, "cache.json"),
		DeviceID:   deviceID(filepath.Join(*state, "device-id")),
		DeviceName: "webssh-vaultcheck",
	}
	password := env["WEBSSH_VW_PASSWORD"]
	if cfg.ServerURL == "" || cfg.Email == "" || password == "" {
		fatal(errors.New("dev.env 里缺少 WEBSSH_VW_URL / WEBSSH_VW_EMAIL / WEBSSH_VW_PASSWORD"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	v := vault.Open(cfg)

	if flag.Arg(0) == "offline" {
		v.Client().HTTP = &http.Client{Transport: failing{}}
		if _, err := v.Unlock(ctx, password+"x", ""); !errors.Is(err, vault.ErrInvalidCredentials) {
			fatal(fmt.Errorf("错误主密码未被拒绝: %v", err))
		}
		online, err := v.Unlock(ctx, password, "")
		if err != nil || online {
			fatal(fmt.Errorf("离线解锁失败: online=%v err=%v", online, err))
		}
		items, _ := v.Items()
		_, err = v.SaveItem(ctx, vault.Item{Type: vault.CipherLogin, Name: "x"})
		fmt.Printf("离线解锁成功，条目 %d 条；错误主密码被拒绝；离线写入结果: %v\n", len(items), err)
		return
	}

	start := time.Now()
	online, err := v.Unlock(ctx, password, "")
	if err != nil {
		fatal(err)
	}
	fmt.Fprintf(os.Stderr, "解锁成功 online=%v kdf=%+v 用时 %s\n", online, v.KDF(), time.Since(start).Round(time.Millisecond))

	switch flag.Arg(0) {
	case "dump":
		items, _ := v.Items()
		folders, _ := v.Folders()
		type outField struct {
			Type  int    `json:"type"`
			Name  string `json:"name"`
			Value string `json:"value"`
		}
		type outItem struct {
			ID, Name, Notes, Username, Password, FolderID, Unreadable string
			Type                                                      int
			URIs                                                      []string
			Fields                                                    []outField
		}
		out := struct {
			Folders []vault.Folder
			Items   []outItem
		}{Folders: folders}
		for _, it := range items {
			o := outItem{ID: it.ID, Name: it.Name, Notes: it.Notes, Username: it.Username, Password: it.Password,
				FolderID: it.FolderID, Unreadable: it.Unreadable, Type: it.Type, URIs: it.URIs}
			for _, f := range it.Fields {
				o.Fields = append(o.Fields, outField{f.Type, f.Name, f.Value})
			}
			out.Items = append(out.Items, o)
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		if err := os.WriteFile(flag.Arg(1), b, 0o600); err != nil {
			fatal(err)
		}
		fmt.Printf("条目 %d 条，文件夹 %d 个\n", len(items), len(folders))
	case "create":
		it := vault.Item{Type: vault.CipherLogin, Name: "webssh-phase0-go", Username: "root", Password: "Go 写入的密码 ✓",
			URIs: []string{"ssh://192.0.2.10:2222"}, Notes: "由 vaultcheck 创建"}
		it.SetField("private_key", "-----BEGIN OPENSSH PRIVATE KEY-----\nZmFrZQ==\n-----END OPENSSH PRIVATE KEY-----\n", vault.FieldHidden)
		it.SetField("passphrase", "口令 pass", vault.FieldHidden)
		it.SetField("host_key", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFake", vault.FieldText)
		it.SetField("exit_node", "", vault.FieldText)
		it.SetField("route", "auto", vault.FieldText)
		saved, err := v.SaveItem(ctx, it)
		if err != nil {
			fatal(err)
		}
		fmt.Println(saved.ID)
	case "modify":
		it, err := v.Item(flag.Arg(1))
		if err != nil {
			fatal(err)
		}
		it.SetField("host_key", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIModified", vault.FieldText)
		it.SetField("exit_node", "node-phase0", vault.FieldText)
		it.URIs = []string{"ssh://192.0.2.20:22"}
		if _, err := v.SaveItem(ctx, it); err != nil {
			fatal(err)
		}
		fmt.Println("已修改")
	case "trash":
		if err := v.TrashItem(ctx, flag.Arg(1)); err != nil {
			fatal(err)
		}
		fmt.Println("已移入回收站")
	default:
		fatal(fmt.Errorf("未知命令 %q", flag.Arg(0)))
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "失败:", err)
	os.Exit(1)
}
