// webssh-client 是远程客户端：没有 Web 界面，只有命令行。它连上自己的 Relay，
// 把这台机器作为一个节点接入，并能操作其他节点。
//
//	webssh-client install [-data 目录]     装成自启服务并启动（Linux 上要 root）
//	webssh-client uninstall               移除自启和程序文件，数据目录保留
//	webssh-client version                 显示版本
//	webssh-client -selftest               自检后退出（更新时由旧版本调用）
//
// 其余子命令在各自的文件里用 register 加入 commands。
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/xuebkgithub/webssh/internal/clientcfg"
)

var version = "dev"

// command 是一个子命令。run 拿到的是子命令名之后的参数。
type command struct {
	summary string
	run     func(args []string, stdout, stderr io.Writer) int
}

// commands 是子命令表。后续的 join、sync、status、run、sessions、files、update 等
// 在各自文件的 init 里调用 register 加入，不用改这里。
var commands = map[string]command{}

func register(name string, c command) {
	if _, dup := commands[name]; dup {
		panic("重复注册的子命令: " + name)
	}
	commands[name] = c
}

func init() {
	register("install", command{"装成自启服务并启动", runInstall})
	register("uninstall", command{"移除自启和程序文件，数据目录保留", runUninstall})
	register("version", command{"显示版本", func(_ []string, stdout, _ io.Writer) int {
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	}})
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run 是测试入口：返回退出码，用法错误是 2。
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printHelp(stderr)
		return 2
	}
	switch args[0] {
	case "help", "-h", "-help", "--help":
		printHelp(stdout)
		return 0
	case "-version", "--version":
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	}
	if c, ok := commands[args[0]]; ok {
		return c.run(args[1:], stdout, stderr)
	}
	if args[0] != "" && args[0][0] == '-' {
		return runBare(args, stdout, stderr)
	}
	_, _ = fmt.Fprintf(stderr, "未知命令 %q，用 webssh-client help 查看可用的命令\n", args[0])
	return 2
}

func printHelp(w io.Writer) {
	_, _ = fmt.Fprintln(w, "用法: webssh-client <命令> [参数]")
	_, _ = fmt.Fprintln(w, "命令:")
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		_, _ = fmt.Fprintf(w, "  %-12s %s\n", n, commands[n].summary)
	}
	_, _ = fmt.Fprintln(w, "通用参数: -data <数据目录>（或环境变量 WEBSSH_DATA），默认在用户配置目录下的 webssh-client")
}

// runBare 处理只有选项没有子命令的调用，目前只有 -selftest。
func runBare(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("webssh-client", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := dataFlag(fs)
	selfTest := fs.Bool("selftest", false, "自检后退出（更新时由旧版本调用）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !*selfTest {
		printHelp(stderr)
		return 2
	}
	dir, err := resolveDataDir(*dataDir)
	if err == nil {
		err = selfTestDir(dir)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "失败:", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "selftest ok "+version)
	return 0
}

// selfTestDir 检查新版本能读懂数据目录里的配置。不创建任何文件。
func selfTestDir(dir string) error {
	_, err := clientcfg.Load(dir)
	return err
}

// dataFlag 登记 -data：默认取环境变量 WEBSSH_DATA。
func dataFlag(fs *flag.FlagSet) *string {
	return fs.String("data", os.Getenv("WEBSSH_DATA"), "数据目录（默认在用户配置目录下的 webssh-client）")
}

// resolveDataDir 补全默认数据目录并转成绝对路径。
func resolveDataDir(d string) (string, error) {
	if d == "" {
		cfg, err := os.UserConfigDir()
		if err != nil {
			return "", fmt.Errorf("找不到默认数据目录，请用 -data 指定: %w", err)
		}
		d = filepath.Join(cfg, "webssh-client")
	}
	abs, err := filepath.Abs(d)
	if err != nil {
		return "", errors.New("数据目录路径无效: " + d)
	}
	return abs, nil
}
