package relay

import (
	"bufio"
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"sync"
	"time"
)

// 管理操作的审计：每次操作一条，写 Relay 的日志、追加到数据目录的文件、
// 并在内存里留最近的一段供管理接口查。只记经管理端口做的操作，查询不记。

const (
	auditKeep            = 500
	auditDefaultMaxBytes = 5 << 20
)

// auditEntry 是一条审计记录。里面没有任何令牌。
type auditEntry struct {
	Time   time.Time `json:"time"`
	Action string    `json:"action"` // relay.close、user.kick、user.disable、user.enable
	Target string    `json:"target"` // 中转的编号、邮箱，或 shared
	Result string    `json:"result"` // ok、not_found、bad_request、failed
	Source string    `json:"source"` // 请求的来源地址
	// ClaimedBy 是请求在 X-WebSSH-User 里自报的邮箱，未经验证：只有一个管理令牌，
	// Relay 分不清是哪个管理员。
	ClaimedBy string `json:"claimedBy"`
}

type auditLog struct {
	path     string
	maxBytes int64
	log      *slog.Logger

	mu     sync.Mutex
	recent []auditEntry // 从旧到新，最多 auditKeep 条
	warned bool
	// tailChecked 表示已经看过文件的结尾是不是完整的一行，见 append。
	tailChecked bool
}

// openAudit 打开审计记录。path 为空表示只放在内存里。启动时从文件读回最近的一段：
// 先读轮换出去的上一个文件，再读当前的。
func openAudit(path string, maxBytes int64, log *slog.Logger) *auditLog {
	if maxBytes <= 0 {
		maxBytes = auditDefaultMaxBytes
	}
	a := &auditLog{path: path, maxBytes: maxBytes, log: log}
	if path == "" {
		return a
	}
	for _, p := range []string{path + ".1", path} {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			var e auditEntry
			if json.Unmarshal(sc.Bytes(), &e) == nil && e.Action != "" {
				a.push(e)
			}
		}
	}
	return a
}

func (a *auditLog) push(e auditEntry) {
	a.recent = append(a.recent, e)
	if n := len(a.recent); n > auditKeep {
		a.recent = append([]auditEntry(nil), a.recent[n-auditKeep:]...)
	}
}

// record 记一条。返回它有没有写进文件（没有配置文件时算写进了）。
// 写不了文件不影响别的：操作已经做了，这一条仍然进日志和内存。
func (a *auditLog) record(e auditEntry) (saved bool) {
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	a.log.Info("管理操作", "action", e.Action, "target", e.Target, "result", e.Result, "source", e.Source, "claimedBy", e.ClaimedBy)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.push(e)
	if a.path == "" {
		return true
	}
	line, _ := json.Marshal(e)
	if err := a.append(append(line, '\n')); err != nil {
		if !a.warned {
			a.log.Warn("审计记录写不进文件，只留在日志和内存里", "file", a.path, "err", err)
		}
		a.warned = true
		return false
	}
	a.warned = false
	return true
}

// append 往文件末尾加一行，加之前文件已经到上限的先轮换：当前的改名为 .1，覆盖上一个。
func (a *auditLog) append(line []byte) error {
	if fi, err := os.Stat(a.path); err == nil && fi.Size()+int64(len(line)) > a.maxBytes {
		if err := os.Rename(a.path, a.path+".1"); err != nil {
			return err
		}
		a.tailChecked = true // 新文件，没有半行
	}
	f, err := os.OpenFile(a.path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	// 0600 只在新建时生效，已经在的文件权限宽了的这里收紧。
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	// 上次崩溃可能留下半行。第一次追加之前看一眼结尾，不完整的先补一个换行，
	// 免得这一条接在半行后面，两条一起读不出来。
	if !a.tailChecked {
		a.tailChecked = true
		if fi, err := f.Stat(); err == nil && fi.Size() > 0 {
			last := make([]byte, 1)
			if _, err := f.ReadAt(last, fi.Size()-1); err == nil && last[0] != '\n' {
				line = append([]byte{'\n'}, line...)
			}
		}
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// list 返回最近的记录，从新到旧。
func (a *auditLog) list() []auditEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]auditEntry, len(a.recent))
	for i, e := range a.recent {
		out[len(a.recent)-1-i] = e
	}
	return out
}
