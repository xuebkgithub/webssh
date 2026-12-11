// release 是发布用的小工具，由 CI 调用。
//
//	release keygen <私钥文件>              生成发布密钥：私钥写入文件，公钥打印出来
//	release manifest -version X -dir DIR   为 DIR 里的 webssh-agent-*、webssh-client-* 和 relay/webssh-relay-* 生成 manifest.json 和签名
//
// manifest 子命令从环境变量 WEBSSH_RELEASE_KEY 读取私钥（keygen 写出的那一行）。
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/update"
)

func main() {
	if len(os.Args) < 2 {
		fatal("用法: release keygen <私钥文件> | release manifest -version X -dir DIR")
	}
	switch os.Args[1] {
	case "keygen":
		if len(os.Args) != 3 {
			fatal("用法: release keygen <私钥文件>")
		}
		keygen(os.Args[2])
	case "manifest":
		fs := flag.NewFlagSet("manifest", flag.ExitOnError)
		version := fs.String("version", "", "版本号，主.次.修订")
		dir := fs.String("dir", "dist", "程序文件所在目录")
		protocol := fs.Int("protocol", 1, "协议版本")
		fs.Parse(os.Args[2:])
		manifest(strings.TrimPrefix(*version, "v"), *dir, *protocol)
	default:
		fatal("未知命令 " + os.Args[1])
	}
}

func keygen(path string) {
	if _, err := os.Stat(path); err == nil {
		fatal(path + " 已存在，不覆盖")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		fatal(err.Error())
	}
	seed := base64.StdEncoding.EncodeToString(priv.Seed())
	if err := os.WriteFile(path, []byte(seed+"\n"), 0o600); err != nil {
		fatal(err.Error())
	}
	fmt.Println(base64.StdEncoding.EncodeToString(pub))
}

func manifest(version, dir string, protocol int) {
	if !update.IsRelease(version) {
		fatal("版本号应为 主.次.修订 的形式")
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(os.Getenv("WEBSSH_RELEASE_KEY")))
	if err != nil || len(seed) != ed25519.SeedSize {
		fatal("环境变量 WEBSSH_RELEASE_KEY 不是有效的发布私钥")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	m, err := buildManifest(version, dir, protocol)
	if err != nil {
		fatal(err.Error())
	}
	data, _ := json.MarshalIndent(m, "", "  ")
	data = append(data, '\n')
	must(os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o644))
	must(os.WriteFile(filepath.Join(dir, "manifest.json.sig"), update.Sign(priv, data), 0o644))
	pub := base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey))
	fmt.Printf("版本 %s，%d 个文件，签名公钥 %s\n", version, len(m.Files), pub)
	if pub != strings.TrimSpace(update.PublicKey) {
		fmt.Fprintln(os.Stderr, "警告: 这把私钥与程序里内置的公钥不匹配，Agent 不会接受这次发布")
	}
}

// buildManifest 收集 dir 里的 webssh-agent-*、webssh-client-* 和 relay/webssh-relay-*，记下摘要和大小。
func buildManifest(version, dir string, protocol int) (update.Manifest, error) {
	m := update.Manifest{Version: version, Protocol: protocol, ReleasedAt: time.Now().UTC().Format(time.RFC3339), Files: map[string]update.File{}}
	paths, _ := filepath.Glob(filepath.Join(dir, "webssh-agent-*"))
	if len(paths) == 0 {
		return m, errors.New(dir + " 里没有 webssh-agent-* 文件")
	}
	// 客户端的程序和 Agent 的在同一层；install.sh 靠清单核对它们的摘要。
	clients, _ := filepath.Glob(filepath.Join(dir, "webssh-client-*"))
	paths = append(paths, clients...)
	// Relay 的程序在 relay/ 子目录里（make relay-cross），发布时和 Agent 的放在同一层，
	// 清单里按文件名记。webssh-relay update 靠它核对下载到的程序。
	relays, _ := filepath.Glob(filepath.Join(dir, "relay", "webssh-relay-*"))
	paths = append(paths, relays...)
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			return m, err
		}
		sum := sha256.Sum256(b)
		m.Files[filepath.Base(p)] = update.File{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(b))}
	}
	return m, nil
}

func must(err error) {
	if err != nil {
		fatal(err.Error())
	}
}

func fatal(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}
