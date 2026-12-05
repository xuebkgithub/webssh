package webapi

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/xuebkgithub/webssh/internal/asset"
	"github.com/xuebkgithub/webssh/internal/forward"
	"github.com/xuebkgithub/webssh/internal/logx"
	"github.com/xuebkgithub/webssh/internal/node"
	"github.com/xuebkgithub/webssh/internal/tunnel"
	"github.com/xuebkgithub/webssh/internal/vault"
)

// 端口转发在主进程里的那一半：从保险库里的资产算出本机该运行哪些转发，交给
// internal/forward 去监听和搬数据。方案见 docs/端口转发与保险库中转方案.md 第 4 节。

// forwardState 记着本机这一次运行里对转发做过的手动操作。都不落盘：转发的设置全在保险库里。
type forwardState struct {
	mgr *forward.Manager
	// reconciling 让对账一次只做一遍。
	reconciling sync.Mutex

	mu sync.Mutex
	// stopped 是被手动停掉的自动启动的转发，这次解锁期间不再自动拉起。
	stopped map[string]bool
	// errs 是没能启动起来的转发和原因（端口被占用等），界面上显示成"出错"。
	errs map[string]string
}

func (s *Server) initForwards() {
	fl := logx.Component(s.rootLog, "forward")
	s.forwards = &forwardState{stopped: map[string]bool{}, errs: map[string]string{}}
	s.forwards.mgr = &forward.Manager{
		DialTCP: func(ctx context.Context, spec forward.Spec, addr string) (net.Conn, error) {
			if spec.ExitNode == s.node.NodeID() {
				return s.dialDirect(ctx, addr, 5*time.Second)
			}
			return s.dialer.Dial(ctx, spec.ExitNode, addr)
		},
		DialUDP: func(ctx context.Context, spec forward.Spec, addr string) (forward.PacketConn, error) {
			if spec.ExitNode == s.node.NodeID() {
				ua, err := net.ResolveUDPAddr("udp", addr)
				if err != nil {
					return nil, &tunnel.TargetError{Reason: "解析不了目标地址"}
				}
				c, err := net.DialUDP("udp", nil, ua)
				if err != nil {
					return nil, &tunnel.TargetError{Reason: "连接被拒绝或不可达"}
				}
				return forward.DirectUDP(c), nil
			}
			return s.dialer.DialUDP(ctx, spec.ExitNode, addr)
		},
		Probe: func(ctx context.Context, spec forward.Spec) error {
			if spec.ExitNode == s.node.NodeID() {
				return nil
			}
			_, err := s.dialer.Ping(ctx, spec.ExitNode)
			return err
		},
		Describe: func(err error) string {
			if errors.Is(err, vault.ErrLocked) {
				return "保险库已锁定，到出口节点的隧道断了没法重建，解锁后会自己恢复"
			}
			if errors.Is(err, tunnel.ErrUDPUnsupported) {
				return "出口节点的 Agent 版本不支持 UDP 转发，请先更新它"
			}
			var te *tunnel.TargetError
			if errors.As(err, &te) {
				return "出口节点连不上目标（" + te.Reason + "）"
			}
			return s.toAPIError(err).Message
		},
		LogFor: func(spec forward.Spec) *slog.Logger { return logx.Machine(fl, spec.ID, spec.Name) },
	}
}

// forwardSpec 算出一条转发资产在本机上该怎么运行。listener 表示本机是它的监听节点；
// 不是的话也能手动启动：只绑 127.0.0.1，用默认端口。
func (s *Server) forwardSpec(a asset.Asset) (spec forward.Spec, listener, auto bool) {
	spec = forward.Spec{ID: a.ID, Name: a.Name, Kind: a.Kind, ExitNode: a.ExitNode, Port: a.DefaultListenPort()}
	if a.Kind != asset.KindSOCKS5 {
		spec.Target = a.Addr()
	} else {
		spec.Username, spec.Password = a.Username, a.Password
	}
	if self := s.node.NodeID(); self != "" {
		if ln, ok := a.Listen[self]; ok {
			listener, auto = true, ln.Auto
			spec.LAN = ln.LAN
			if ln.Port > 0 {
				spec.Port = ln.Port
			}
		}
	}
	return spec, listener, auto
}

// forwardAssets 返回保险库里所有的转发资产。
func forwardAssets(v *vault.Vault) (map[string]asset.Asset, error) {
	items, err := v.Items()
	if err != nil {
		return nil, err
	}
	out := map[string]asset.Asset{}
	for _, it := range items {
		if it.Deleted {
			continue
		}
		if a, ok := asset.FromItem(it); ok && a.IsForward() {
			out[a.ID] = a
		}
	}
	return out, nil
}

// reconcileForwards 让本机运行的转发跟上保险库：解锁、同步、改资产之后调用。
// 资产没了的停掉，设置变了的重启，该自动启动而没在运行的启动起来。保险库锁着时什么都不做：
// 运行中的转发照旧（D74）。
func (s *Server) reconcileForwards() {
	v := s.v()
	if v == nil || !v.Status().Unlocked {
		return
	}
	f := s.forwards
	f.reconciling.Lock()
	defer f.reconciling.Unlock()
	assets, err := forwardAssets(v)
	if err != nil {
		return
	}
	for _, id := range f.mgr.Running() {
		a, ok := assets[id]
		if !ok {
			f.mgr.Stop(id)
			continue
		}
		want, _, _ := s.forwardSpec(a)
		if have, _ := f.mgr.Spec(id); have != want {
			s.startForward(want)
		}
	}
	f.mu.Lock()
	for id := range f.errs {
		if _, ok := assets[id]; !ok {
			delete(f.errs, id)
		}
	}
	for id := range f.stopped {
		if _, ok := assets[id]; !ok {
			delete(f.stopped, id)
		}
	}
	f.mu.Unlock()
	for id, a := range assets {
		spec, _, auto := s.forwardSpec(a)
		if !auto {
			continue
		}
		if _, running := f.mgr.Spec(id); running {
			continue
		}
		f.mu.Lock()
		skip := f.stopped[id]
		f.mu.Unlock()
		if !skip {
			s.startForward(spec)
		}
	}
}

// startForward 启动（或重启）一条转发，并把结果记下来给界面看。
func (s *Server) startForward(spec forward.Spec) error {
	f := s.forwards
	err := f.mgr.Start(spec)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err != nil {
		f.errs[spec.ID] = forwardStartMessage(err, spec)
		return err
	}
	delete(f.errs, spec.ID)
	return nil
}

func forwardStartMessage(err error, spec forward.Spec) string {
	switch {
	case errors.Is(err, forward.ErrPortInUse):
		return "本机的端口 " + strconv.Itoa(spec.Port) + " 已经被别的程序占用，换一个端口再试"
	case errors.Is(err, forward.ErrPortDenied):
		return "没有权限监听端口 " + strconv.Itoa(spec.Port) + "，换一个 1024 以上的端口再试"
	}
	return "监听失败：" + err.Error()
}

// forwardView 是 GET /forwards 里的一项。
type forwardView struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Target   string `json:"target,omitempty"`
	Web      string `json:"web,omitempty"`
	ExitNode string `json:"exitNode"`
	ExitName string `json:"exitName,omitempty"`
	// State 是 stopped、listening 或 error（没能启动起来，Error 里是原因）。
	State string `json:"state"`
	Error string `json:"error,omitempty"`
	// Listener 表示本机是这条转发的监听节点；Auto、Port、LAN 是本机生效的设置。
	Listener bool `json:"listener"`
	Auto     bool `json:"auto"`
	Port     int  `json:"port"`
	LAN      bool `json:"lan"`
	// Via 是到出口节点的路径：local（本机就是出口节点）、relay、p2p、derp:<区域> 等。
	Via string `json:"via,omitempty"`
	// 下面是运行中才有的。
	Listen    string     `json:"listen,omitempty"`
	Conns     int        `json:"conns"`
	Total     int64      `json:"total"`
	BytesUp   int64      `json:"bytesUp"`
	BytesDown int64      `json:"bytesDown"`
	Since     *time.Time `json:"since,omitempty"`
	Ready     bool       `json:"ready"`
	LastError string     `json:"lastError,omitempty"`
	LastErrAt *time.Time `json:"lastErrorAt,omitempty"`
}

func (v *forwardView) fill(st forward.Status) {
	v.State, v.Listen, v.Port, v.LAN = forward.StateListening, st.Listen, st.Port, st.LAN
	v.Conns, v.Total, v.BytesUp, v.BytesDown, v.Ready = st.Conns, st.Total, st.BytesUp, st.BytesDown, st.Ready
	since := st.Since
	v.Since = &since
	if st.LastError != "" {
		v.LastError = st.LastError
		at := st.LastErrAt
		v.LastErrAt = &at
	}
}

// forwardVia 返回本机到出口节点此刻走的路径。
func (s *Server) forwardVia(ctx context.Context, acc *node.Account, exit string) string {
	if exit == s.node.NodeID() {
		return "local"
	}
	if acc == nil {
		return ""
	}
	if acc.Mode() == node.TransportRelay {
		return "relay"
	}
	if n, ok := acc.Node(exit); ok && n.TailnetAddr != "" {
		return s.peersCached(ctx)[n.TailnetAddr].Path
	}
	return ""
}

// handleListForwards 列出转发资产在本机上的情况。保险库锁着时读不到资产，只列正在运行的。
func (s *Server) handleListForwards(w http.ResponseWriter, r *http.Request) error {
	f := s.forwards
	out := []forwardView{}
	v := s.v()
	unlocked := v != nil && v.Status().Unlocked
	if unlocked {
		s.touch()
		assets, err := forwardAssets(v)
		if err != nil {
			return err
		}
		acc, _ := node.LoadAccount(v)
		for _, a := range assets {
			spec, listener, auto := s.forwardSpec(a)
			fv := forwardView{ID: a.ID, Name: a.Name, Kind: a.Kind, Target: spec.Target, Web: a.Web, ExitNode: a.ExitNode,
				State: "stopped", Listener: listener, Auto: auto, Port: spec.Port, LAN: spec.LAN}
			if acc != nil {
				if n, ok := acc.Node(a.ExitNode); ok {
					fv.ExitName = n.Name
				}
			}
			if st, ok := f.mgr.Status(a.ID); ok {
				fv.fill(st)
				fv.Via = s.forwardVia(r.Context(), acc, a.ExitNode)
			} else {
				f.mu.Lock()
				if msg := f.errs[a.ID]; msg != "" {
					fv.State, fv.Error = forward.StateError, msg
				}
				f.mu.Unlock()
			}
			out = append(out, fv)
		}
	} else {
		for _, id := range f.mgr.Running() {
			spec, ok := f.mgr.Spec(id)
			st, ok2 := f.mgr.Status(id)
			if !ok || !ok2 {
				continue
			}
			fv := forwardView{ID: id, Name: spec.Name, Kind: spec.Kind, Target: spec.Target, ExitNode: spec.ExitNode}
			fv.fill(st)
			out = append(out, fv)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	writeJSON(w, http.StatusOK, map[string]any{"forwards": out, "node": s.node.NodeID(), "locked": !unlocked})
	return nil
}

func (s *Server) handleStartForward(w http.ResponseWriter, r *http.Request) error {
	v, err := s.unlockedVault()
	if err != nil {
		return err
	}
	it, err := v.Item(r.PathValue("id"))
	if err != nil {
		return err
	}
	a, ok := asset.FromItem(it)
	if !ok || !a.IsForward() {
		return vault.ErrNotFound
	}
	if err := a.Validate(); err != nil {
		return badRequest("这条转发的设置不完整：" + err.Error())
	}
	spec, _, _ := s.forwardSpec(a)
	f := s.forwards
	f.mu.Lock()
	delete(f.stopped, a.ID)
	f.mu.Unlock()
	if err := s.startForward(spec); err != nil {
		msg := forwardStartMessage(err, spec)
		switch {
		case errors.Is(err, forward.ErrPortInUse):
			return &apiError{Status: http.StatusConflict, Code: "FORWARD_PORT_IN_USE", Message: msg}
		case errors.Is(err, forward.ErrPortDenied):
			return &apiError{Status: http.StatusForbidden, Code: "FORWARD_PORT_DENIED", Message: msg}
		}
		return &apiError{Status: http.StatusBadGateway, Code: "FORWARD_FAILED", Message: msg}
	}
	st, _ := f.mgr.Status(a.ID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "listen": st.Listen})
	return nil
}

// handleStopForward 停止一条转发。保险库锁着时也能停。
func (s *Server) handleStopForward(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	f := s.forwards
	stopped := f.mgr.Stop(id)
	f.mu.Lock()
	// 自动启动的转发被手动停掉后，这次解锁期间不再自己起来。
	f.stopped[id] = true
	delete(f.errs, id)
	f.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stopped": stopped})
	return nil
}
