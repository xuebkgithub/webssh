package main

import (
	"fmt"
	"net/url"
	"strconv"
)

// 端口转发的子命令。转发的设置全在保险库的资产里，set、unset 改的是资产。
// 约定见 docs/端口转发与保险库中转方案.md 第 4.8 节。

func forwardStateText(f obj) string {
	switch str(f, "state") {
	case "listening":
		if e := str(f, "lastError"); e != "" {
			return "运行中（最近失败：" + e + "）"
		}
		return "运行中"
	case "error":
		return "出错：" + str(f, "error")
	}
	return "已停止"
}

func cmdForward(c *cli, args []string) error {
	if len(args) == 0 {
		args = []string{"list"}
	}
	var out obj
	if err := c.call("GET", "/forwards", nil, &out); err != nil {
		return err
	}
	forwards := list(out, "forwards")
	switch args[0] {
	case "list":
		if c.emit(out) {
			return nil
		}
		if truthy(out, "locked") {
			fmt.Fprintln(c.out, "保险库已锁定，下面只有正在运行的转发。解锁后能看到全部：webssh-agent login")
		}
		if len(forwards) == 0 {
			fmt.Fprintln(c.out, "没有端口转发。在界面里新建一条“端口转发”资产")
			return nil
		}
		tw := c.table()
		fmt.Fprintln(tw, "名称\t类型\t目标\t出口节点\t本机地址\t自动\t局域网\t连接\t上行\t下行\t状态")
		for _, f := range forwards {
			target := str(f, "target")
			if target == "" {
				target = "（由客户端指定）"
			}
			exit := str(f, "exitName")
			if exit == "" {
				exit = str(f, "exitNode")
			}
			listen := str(f, "listen")
			if listen == "" {
				host := "127.0.0.1"
				if truthy(f, "lan") {
					host = "0.0.0.0"
				}
				listen = host + ":" + strconv.FormatInt(num(f, "port"), 10)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", str(f, "name"), str(f, "kind"), target, exit, listen,
				yesNo(truthy(f, "auto")), yesNo(truthy(f, "lan")), num(f, "conns"), sizeText(num(f, "bytesUp")), sizeText(num(f, "bytesDown")), forwardStateText(f))
		}
		return tw.Flush()
	case "start", "stop":
		if len(args) != 2 {
			return usageError("写法是 forward " + args[0] + " <名称或 ID>")
		}
		id, err := pick(forwards, args[1], "端口转发")
		if err != nil {
			return err
		}
		var res obj
		if err := c.call("POST", "/forwards/"+url.PathEscape(id)+"/"+args[0], nil, &res); err != nil {
			return err
		}
		if c.emit(res) {
			return nil
		}
		if args[0] == "start" {
			fmt.Fprintln(c.out, "已启动，本机地址", str(res, "listen"))
		} else {
			fmt.Fprintln(c.out, "已停止")
		}
		return nil
	case "set", "unset":
		if len(args) != 2 {
			return usageError("写法是 forward " + args[0] + " <名称或 ID> [-node 节点] ...")
		}
		return c.forwardSet(forwards, str(out, "node"), args[1], args[0] == "unset")
	}
	return usageError("不认识的子命令 " + args[0])
}

// forwardSet 改一条转发在某个节点上的设置（自动启动、端口、局域网），或把节点从监听节点里去掉。
func (c *cli) forwardSet(forwards []obj, self, key string, remove bool) error {
	id, err := pick(forwards, key, "端口转发")
	if err != nil {
		return err
	}
	nodeID := self
	if c.fwNode != "" {
		var nodes obj
		if err := c.call("GET", "/nodes", nil, &nodes); err != nil {
			return err
		}
		if nodeID, err = pick(list(nodes, "nodes"), c.fwNode, "节点"); err != nil {
			return err
		}
	}
	if nodeID == "" {
		return fmt.Errorf("本机还没有登记为节点，不能当监听节点。先执行 webssh-agent node enroll，或用 -node 指定另一台")
	}
	var assets obj
	if err := c.call("GET", "/assets", nil, &assets); err != nil {
		return err
	}
	var listen obj
	for _, a := range list(assets, "assets") {
		if str(a, "id") == id {
			listen = sub(a, "listen")
		}
	}
	if listen == nil {
		listen = obj{}
	}
	entry := sub(listen, nodeID)
	_, had := listen[nodeID]
	if remove {
		if !had {
			fmt.Fprintln(c.out, "这个节点本来就不是它的监听节点")
			return nil
		}
		delete(listen, nodeID)
	} else {
		if entry == nil {
			entry = obj{}
		}
		if c.fwAuto != "" {
			b, err := parseBool(c.fwAuto)
			if err != nil {
				return usageError("-auto 写 on 或 off")
			}
			entry["auto"] = b
		}
		if c.fwLAN != "" {
			b, err := parseBool(c.fwLAN)
			if err != nil {
				return usageError("-lan 写 on 或 off")
			}
			entry["lan"] = b
		}
		if c.fwPort >= 0 {
			if c.fwPort > 65535 {
				return usageError("-port 应在 1 到 65535 之间，0 表示用资产的默认端口")
			}
			entry["port"] = c.fwPort
		}
		if _, ok := entry["auto"]; !ok {
			entry["auto"] = false
		}
		listen[nodeID] = entry
	}
	var saved obj
	if err := c.call("PATCH", "/assets/"+url.PathEscape(id), obj{"listen": listen}, &saved); err != nil {
		return err
	}
	if c.emit(saved) {
		return nil
	}
	if remove {
		fmt.Fprintln(c.out, "已把节点", nodeID, "从监听节点里去掉。那台机器下次同步后生效")
		return nil
	}
	e := sub(sub(saved, "listen"), nodeID)
	port := "默认"
	if p := num(e, "port"); p > 0 {
		port = strconv.FormatInt(p, 10)
	}
	fmt.Fprintf(c.out, "节点 %s：自动启动 %s，端口 %s，允许局域网设备连接 %s。", nodeID, yesNo(truthy(e, "auto")), port, yesNo(truthy(e, "lan")))
	if nodeID == self {
		fmt.Fprintln(c.out, "本机已生效")
	} else {
		fmt.Fprintln(c.out, "那台机器下次同步后生效")
	}
	return nil
}
