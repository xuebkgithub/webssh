package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xuebkgithub/webssh/internal/clitable"
)

// 安装记录：install 在这台机器上做了什么。它有三个用处——
// 重新运行 install 时沿用上一次的数据目录；认出服务配置是不是被手工改过；
// uninstall -purge 时只删 install 自己建的东西。
//
// 记录不放在数据目录里：数据目录可以换，要靠它才找得到。

// recordPath 是安装记录的位置。写成变量是为了测试里能换成临时目录。
var recordPath = "/etc/webssh-relay/install.json"

// 保留多少条操作历史。
const keepHistory = 20

const (
	actionInstall   = "install"   // 第一次安装
	actionReinstall = "reinstall" // 同一个版本再装一次（多半是改配置）
	actionUpgrade   = "upgrade"   // 换成更高的版本
	actionChange    = "change"    // 换成别的版本（回退，或开发构建）
	actionUninstall = "uninstall"
)

var actionNames = map[string]string{
	actionInstall: "安装", actionReinstall: "重新安装", actionUpgrade: "升级",
	actionChange: "换版本", actionUninstall: "卸载",
}

type recordEntry struct {
	Time   time.Time `json:"time"`
	Action string    `json:"action"`
	From   string    `json:"from,omitempty"` // 之前的版本
	To     string    `json:"to,omitempty"`   // 之后的版本
	// Changed 是这次改了的配置项，只记名字不记值。
	Changed []string `json:"changed,omitempty"`
	// Backup 是这次给 relay.toml 留的备份的文件名，在数据目录里。
	Backup string `json:"backup,omitempty"`
	Note   string `json:"note,omitempty"`
}

type installRecord struct {
	Version     string    `json:"version"`
	InstalledAt time.Time `json:"installedAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	DataDir     string    `json:"dataDir"`
	Program     string    `json:"program"`
	Unit        string    `json:"unit"`
	User        string    `json:"user"`
	// 系统用户、数据目录是不是 install 建的。不是的话 uninstall -purge 不删。
	UserCreated    bool `json:"userCreated"`
	DataDirCreated bool `json:"dataDirCreated"`
	// UnitSHA256 是 install 最后一次写出的服务配置的哈希。磁盘上的和它不一样，
	// 就是被手工改过。UnitKept 表示上一次 install 因此没有覆盖它。
	UnitSHA256 string        `json:"unitSha256"`
	UnitKept   bool          `json:"unitKept"`
	History    []recordEntry `json:"history"`
}

// loadRecord 读安装记录。没有时返回 nil、nil。
func loadRecord() (*installRecord, error) {
	b, err := os.ReadFile(recordPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r installRecord
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (r *installRecord) add(e recordEntry) {
	r.History = append(r.History, e)
	if n := len(r.History); n > keepHistory {
		r.History = append([]recordEntry(nil), r.History[n-keepHistory:]...)
	}
}

// save 写安装记录。里面没有令牌这类内容，所有用户可读：不用 root 的管理命令也要靠它找数据目录。
func (r *installRecord) save() error {
	if err := os.MkdirAll(filepath.Dir(recordPath), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(r, "", "  ")
	return writeFileAtomic(recordPath, append(b, '\n'), 0o644)
}

// installInfo 显示安装记录。
func installInfo(w io.Writer, asJSON bool) error {
	rec, err := loadRecord()
	if err != nil {
		return fmt.Errorf("读安装记录 %s: %w", recordPath, err)
	}
	if rec == nil {
		return errors.New("没有安装记录（" + recordPath + "）。没有装成系统服务，或者是 0.9.0 及更早的版本装的：重新运行一次 install 就有了")
	}
	// 服务配置现在是不是和 install 写的一样。
	unitState := "和 install 写的一样"
	modified := false
	if b, err := os.ReadFile(rec.Unit); err != nil {
		unitState = "不存在（已卸载）"
	} else if sha256Hex(string(b)) != rec.UnitSHA256 {
		unitState, modified = "被手工改过，install 不会覆盖（加 -reset-unit 才重写）", true
	}
	if asJSON {
		raw, _ := json.Marshal(rec)
		var m map[string]any
		json.Unmarshal(raw, &m)
		m["unitModified"] = modified
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(m)
	}
	yes := func(b bool) string {
		if b {
			return "install 建的"
		}
		return "原来就有（或没有记录），uninstall -purge 不删"
	}
	const layout = "2006-01-02 15:04:05"
	tw := clitable.New(w)
	fmt.Fprintf(tw, "版本\t%s\n", rec.Version)
	fmt.Fprintf(tw, "首次安装\t%s\n", rec.InstalledAt.Local().Format(layout))
	fmt.Fprintf(tw, "最近一次\t%s\n", rec.UpdatedAt.Local().Format(layout))
	fmt.Fprintf(tw, "程序\t%s\n", rec.Program)
	fmt.Fprintf(tw, "数据目录\t%s（%s）\n", rec.DataDir, yes(rec.DataDirCreated))
	fmt.Fprintf(tw, "配置\t%s\n", filepath.Join(rec.DataDir, "relay.toml"))
	fmt.Fprintf(tw, "系统用户\t%s（%s）\n", rec.User, yes(rec.UserCreated))
	fmt.Fprintf(tw, "服务配置\t%s（%s）\n", rec.Unit, unitState)
	tw.Flush()
	if len(rec.History) > 0 {
		fmt.Fprintln(w)
		tw = clitable.New(w)
		fmt.Fprintln(tw, "时间\t操作\t版本\t改了的配置项\t备份\t说明")
		for _, e := range rec.History {
			ver := e.To
			if e.From != "" && e.To != "" && e.From != e.To {
				ver = e.From + " → " + e.To
			} else if e.To == "" {
				ver = e.From
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", e.Time.Local().Format(layout), cmp(actionNames[e.Action], e.Action),
				ver, cmp(changedText(e.Changed), "-"), cmp(e.Backup, "-"), cmp(e.Note, "-"))
		}
		tw.Flush()
	}
	return nil
}

// changedText 是表格里“改了的配置项”一栏：项多时只写前两个和总数，完整的在 -json 里。
func changedText(keys []string) string {
	if len(keys) <= 3 {
		return strings.Join(keys, ",")
	}
	return fmt.Sprintf("%s 等 %d 项", strings.Join(keys[:2], ","), len(keys))
}
