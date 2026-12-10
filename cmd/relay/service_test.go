package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range settingKeys {
		t.Setenv("WEBSSH_RELAY_"+strings.ToUpper(k), "")
	}
	t.Setenv("WEBSSH_RELAY_DATA", "")
}

// 模板要列全所有配置项，首次生成的配置读回来就是默认值，示例里没有真的令牌。
func TestConfigTemplate(t *testing.T) {
	clearEnv(t)
	have := mentionedKeys(configTemplate)
	for _, k := range settingKeys {
		if !have[k] {
			t.Errorf("模板里没有配置项 %s", k)
		}
	}
	s := defaults()
	if err := parseConfig(initialConfig("token-0123456789abcdef"), "relay.toml", &s, nil); err != nil {
		t.Fatal(err)
	}
	want := defaults()
	want.Token, want.MaxPerSource = "token-0123456789abcdef", 16
	if s.Listen != want.Listen || s.Token != want.Token || s.MaxConnections != want.MaxConnections ||
		s.MaxPerSource != want.MaxPerSource || s.IdleMinutes != want.IdleMinutes || s.TrustedProxy ||
		s.CheckUpdate != want.CheckUpdate || s.VaultUpstream != "" || s.VaultMaxConnections != want.VaultMaxConnections {
		t.Fatalf("首次生成的配置不是默认值: %+v", s)
	}
	// 模板里每一个被注释掉的写法，去掉注释后都要读得通。
	for n, line := range strings.Split(configTemplate, "\n") {
		if _, commented, ok := lineKey(line); ok && commented {
			k, v, _ := strings.Cut(strings.TrimLeft(strings.TrimSpace(line), "# "), "=")
			probe := defaults()
			if err := probe.apply(k, v); err != nil {
				t.Errorf("模板第 %d 行的示例读不通: %v", n+1, err)
			}
		}
	}
	ex := exampleConfig()
	if strings.Contains(ex, tokenPlaceholder) || !strings.Contains(ex, version) {
		t.Fatalf("示例不对:\n%s", ex)
	}
}

// install 往 relay.toml 里写监听地址时，别的行（注释、令牌）要原样留着；重复写不会多出一行。
func TestSetKey(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	before, _, created, err := loadFrom(dir, true)
	if err != nil || !created {
		t.Fatalf("生成配置: %v", err)
	}
	path := filepath.Join(dir, "relay.toml")
	for _, addr := range []string{`"0.0.0.0:9000"`, `"0.0.0.0:8080"`} {
		if err := setKey(path, "listen", addr); err != nil {
			t.Fatal(err)
		}
	}
	if err := setKey(path, "trusted_proxy", "true"); err != nil {
		t.Fatal(err)
	}
	after, src, _, err := loadFrom(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if after.Listen != "0.0.0.0:8080" || !after.TrustedProxy || after.Token != before.Token || src["listen"] != srcFile {
		t.Fatalf("写完后的配置不对: %+v", after)
	}
	b, _ := os.ReadFile(path)
	// 新的一行紧跟在被注释掉的写法后面，不是堆在文件末尾。
	if strings.Count(string(b), "\nlisten =") != 1 || !strings.Contains(string(b), "# listen = \"127.0.0.1:8080\"\nlisten = \"0.0.0.0:8080\"\n") ||
		!strings.Contains(string(b), "# WebSSH Relay 配置") {
		t.Fatalf("文件内容不对:\n%s", b)
	}
	// 没有任何提示的文件：加在最后。
	if got := setKeyIn("token = \"x\"\n", "idle_minutes", "3"); got != "token = \"x\"\nidle_minutes = 3\n" {
		t.Fatalf("%q", got)
	}
	if got := setKeyIn("", "idle_minutes", "3"); got != "idle_minutes = 3\n" {
		t.Fatalf("%q", got)
	}
}

func TestSystemdUnit(t *testing.T) {
	u := systemdUnit("/usr/local/bin/webssh-relay", "/srv/relay data")
	for _, want := range []string{
		`ExecStart="/usr/local/bin/webssh-relay" -data "/srv/relay data"`,
		"User=webssh-relay", `ReadWritePaths="/srv/relay data"`, "WantedBy=multi-user.target",
	} {
		if !strings.Contains(u, want) {
			t.Fatalf("服务配置里应有 %q:\n%s", want, u)
		}
	}
	if got := unitDataDir(u); got != "/srv/relay data" {
		t.Fatalf("从服务配置里读回的数据目录不对: %q", got)
	}
	if got := unitDataDir("[Service]\nExecStart=/usr/local/bin/webssh-relay -data /srv/x\n"); got != "/srv/x" {
		t.Fatalf("%q", got)
	}
	if got := unitDataDir("[Service]\nExecStart=/usr/local/bin/webssh-relay\n"); got != "" {
		t.Fatalf("%q", got)
	}
}

// 安装时的配置：参数 > -config > 现有的 relay.toml > 默认值；有一项不对就整个不算。
func TestPlanConfig(t *testing.T) {
	clearEnv(t)
	// 全新安装，什么都不写：模板加一个新令牌，没有“改了的项”。
	body, changed, s, err := planConfig("", false, "", installOpts{})
	if err != nil || len(changed) != 0 || len(s.Token) < 16 || s.Listen != "127.0.0.1:8080" || !strings.Contains(body, "# listen = ") {
		t.Fatalf("%v %v %+v", err, changed, s)
	}

	// 全部 17 项都能从参数给。
	all := map[string]string{
		"listen": "0.0.0.0:9000", "token": "my-own-token-0123456789", "shared_token": "false", "max_connections": "128",
		"max_connections_per_source": "-1", "idle_minutes": "30", "trusted_proxy": "true", "check_update": "false",
		"update_mirrors": "https://gh-proxy.com", "update_proxy": "socks5://127.0.0.1:1080",
		"vault_upstream": "tcp://vw.example.com:443", "vault_max_connections": "8",
		"admin_listen": "127.0.0.1:8081", "admin_token": "admin-token-0123456789-0123456789", "admin_on_relay_port": "true",
		"tls_cert": "/var/lib/webssh-relay/tls.crt", "tls_key": "/var/lib/webssh-relay/tls.key",
	}
	if len(all) != len(settingKeys) {
		t.Fatal("这个测试要覆盖全部配置项")
	}
	body, changed, s, err = planConfig("", false, "", installOpts{values: all})
	if err != nil {
		t.Fatal(err)
	}
	if s.Listen != "0.0.0.0:9000" || s.Token != "my-own-token-0123456789" || s.SharedToken || s.MaxConnections != 128 || s.MaxPerSource != -1 ||
		s.IdleMinutes != 30 || !s.TrustedProxy || s.CheckUpdate || len(s.UpdateMirrors) != 1 || s.UpdateMirrors[0] != "https://gh-proxy.com/" ||
		s.UpdateProxy != "socks5://127.0.0.1:1080" || s.VaultUpstream != "tcp://vw.example.com:443" || s.VaultMaxConnections != 8 ||
		s.AdminListen != "127.0.0.1:8081" || s.AdminToken != "admin-token-0123456789-0123456789" || !s.AdminOnRelayPort ||
		s.TLSCert != "/var/lib/webssh-relay/tls.crt" || s.TLSKey != "/var/lib/webssh-relay/tls.key" {
		t.Fatalf("%+v", s)
	}
	if len(changed) != len(settingKeys) {
		t.Fatalf("改了的项: %v", changed)
	}
	for _, k := range settingKeys {
		if strings.Count(body, "\n"+k+" =") != 1 {
			t.Fatalf("%s 应正好有一行:\n%s", k, body)
		}
	}

	// 重新安装不带参数：一个字节都不动。
	again, changed, _, err := planConfig(body, true, "", installOpts{})
	if err != nil || again != body || len(changed) != 0 {
		t.Fatalf("不带参数重装不应改动配置: %v %v", err, changed)
	}
	// 写了和现在一样的值：也不算改动。
	again, changed, _, _ = planConfig(body, true, "", installOpts{values: map[string]string{"idle_minutes": "30"}})
	if again != body || len(changed) != 0 {
		t.Fatalf("值没变不应算改动: %v", changed)
	}

	// -config 合并进去，文件里没写的不动；参数优先于它。
	file := "# 我的配置\nidle_minutes = 5\nlisten = \"0.0.0.0:7000\"\n"
	_, changed, s, err = planConfig(body, true, file, installOpts{configFile: "my.toml", values: map[string]string{"idle_minutes": "6"}})
	if err != nil || s.IdleMinutes != 6 || s.Listen != "0.0.0.0:7000" || s.Token != "my-own-token-0123456789" || s.MaxConnections != 128 {
		t.Fatalf("%v %+v", err, s)
	}
	if strings.Join(changed, ",") != "listen,idle_minutes" {
		t.Fatalf("改了的项: %v", changed)
	}

	// -port 只换端口：地址沿用现有的，或 -config 里的。
	_, _, s, err = planConfig(body, true, "", installOpts{port: "9443"})
	if err != nil || s.Listen != "0.0.0.0:9443" {
		t.Fatalf("%v %s", err, s.Listen)
	}
	_, _, s, _ = planConfig(body, true, "listen = \"192.168.1.5:1\"\n", installOpts{configFile: "my.toml", port: "9443"})
	if s.Listen != "192.168.1.5:9443" {
		t.Fatal(s.Listen)
	}
	_, _, s, _ = planConfig("", false, "", installOpts{port: "9443"})
	if s.Listen != "127.0.0.1:9443" {
		t.Fatal(s.Listen)
	}

	// 各种不对的写法都报错。
	bad := []struct {
		file string
		o    installOpts
	}{
		{"", installOpts{port: "9443", values: map[string]string{"listen": "0.0.0.0:1"}}},
		{"", installOpts{port: "70000"}},
		{"", installOpts{port: "abc"}},
		{"", installOpts{values: map[string]string{"listen": "8080"}}},
		{"", installOpts{values: map[string]string{"token": "short"}}},
		{"", installOpts{values: map[string]string{"max_connections": "many"}}},
		{"", installOpts{values: map[string]string{"trusted_proxy": "maybe"}}},
		{"", installOpts{values: map[string]string{"update_mirrors": "http://plain.example"}}},
		{"", installOpts{values: map[string]string{"vault_upstream": "ftp://x"}}},
		{"", installOpts{values: map[string]string{"update_proxy": "a\"b"}}},
		{"nonsense = 1\n", installOpts{configFile: "my.toml"}},
		{"no equal sign\n", installOpts{configFile: "my.toml"}},
		{"idle_minutes = x\n", installOpts{configFile: "my.toml"}},
	}
	for i, c := range bad {
		if _, _, _, err := planConfig(body, true, c.file, c.o); err == nil {
			t.Errorf("第 %d 种写法应报错: %+v %q", i, c.o, c.file)
		}
	}
	// 全新安装只给了 tls_cert、没给 tls_key：两项要同时配置。
	if _, _, _, err := planConfig("", false, "", installOpts{values: map[string]string{"tls_cert": "/x/tls.crt"}}); err == nil {
		t.Error("只给 tls_cert 应报错")
	}
	// 现有的文件本身有错时，install 不往上叠改动。
	if _, _, _, err := planConfig("token = \"my-own-token-0123456789\"\nbogus = 1\n", true, "", installOpts{}); err == nil {
		t.Error("现有配置有错应报错")
	}
}

// 每次重新安装前备份 relay.toml；内容没变不多存一份；只留最近 10 份。
func TestBackupConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "relay.toml")
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.Local)
	os.WriteFile(path, []byte("v0\n"), 0o600)
	name, err := backupConfig(path, now)
	if err != nil || name != "relay.toml.bak-20261205-100000" {
		t.Fatal(name, err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, name)); fi == nil || fi.Mode().Perm() != 0o600 {
		t.Fatal("备份里有令牌，权限应是 0600")
	}
	if name, err := backupConfig(path, now.Add(time.Minute)); err != nil || name != "" {
		t.Fatalf("内容没变不应再备份: %q %v", name, err)
	}
	for i := 1; i <= 14; i++ {
		os.WriteFile(path, []byte("v"+strings.Repeat("x", i)+"\n"), 0o600)
		if name, err := backupConfig(path, now.Add(time.Duration(i)*time.Hour)); err != nil || name == "" {
			t.Fatal(name, err)
		}
	}
	baks, _ := filepath.Glob(path + ".bak-*")
	if len(baks) != keepBackups {
		t.Fatalf("应只留 %d 份，现在 %d 份", keepBackups, len(baks))
	}
	if _, err := os.Stat(path + ".bak-20261205-100000"); err == nil {
		t.Fatal("最早的一份应已删掉")
	}
	latest, _ := os.ReadFile(path + ".bak-20261206-000000")
	if string(latest) != "v"+strings.Repeat("x", 14)+"\n" {
		t.Fatalf("最新的一份不对: %q", latest)
	}
	if _, err := backupConfig(filepath.Join(dir, "nope"), now); err == nil {
		t.Fatal("没有文件应报错")
	}
}

// 服务配置：自己写的可以覆盖，手工改过的留着；数据目录对不上时不能悄悄留着。
func TestDecideUnit(t *testing.T) {
	const dir = "/var/lib/webssh-relay"
	gen := systemdUnit(serviceProgram, dir)
	edited := strings.Replace(gen, "RestartSec=3", "RestartSec=3\nLimitNOFILE=65536", 1)
	oldVersion := strings.Replace(gen, "RestartSec=3", "RestartSec=5", 1) // 假设是旧版本写出来的
	rec := &installRecord{UnitSHA256: sha256Hex(oldVersion)}
	cases := []struct {
		name     string
		existing string
		exists   bool
		dataDir  string
		rec      *installRecord
		reset    bool
		want     string
	}{
		{"没有", "", false, dir, nil, false, unitWrite},
		{"一样", gen, true, dir, nil, false, unitSame},
		{"旧版本写的，有记录", oldVersion, true, dir, rec, false, unitWrite},
		{"手工改过，有记录", edited, true, dir, rec, false, unitKeep},
		{"手工改过，没有记录", edited, true, dir, nil, false, unitKeep},
		{"手工改过，要求重写", edited, true, dir, rec, true, unitReset},
		{"没有记录的旧安装换数据目录", gen, true, "/srv/relay", nil, false, unitWrite},
		{"有记录的换数据目录", oldVersion, true, "/srv/relay", rec, false, unitWrite},
		{"手工改过又换数据目录", edited, true, "/srv/relay", rec, false, ""},
		{"手工改过又换数据目录，要求重写", edited, true, "/srv/relay", rec, true, unitReset},
	}
	for _, c := range cases {
		got, err := decideUnit(c.existing, c.exists, systemdUnit(serviceProgram, c.dataDir), c.dataDir, c.rec, c.reset)
		if got != c.want || (c.want == "") != (err != nil) {
			t.Errorf("%s: 得到 %q %v，应是 %q", c.name, got, err, c.want)
		}
	}
}

// 安装记录：存取、历史只留最近 20 条、管理命令靠它找数据目录。
func TestInstallRecord(t *testing.T) {
	clearEnv(t)
	old := recordPath
	recordPath = filepath.Join(t.TempDir(), "etc", "install.json")
	t.Cleanup(func() { recordPath = old })
	if rec, err := loadRecord(); rec != nil || err != nil {
		t.Fatal(rec, err)
	}
	var sb strings.Builder
	if err := installInfo(&sb, false); err == nil {
		t.Fatal("没有记录时应报错")
	}
	dataDir := t.TempDir()
	rec := &installRecord{Version: "0.9.1", InstalledAt: time.Now(), UpdatedAt: time.Now(), DataDir: dataDir,
		Program: serviceProgram, Unit: filepath.Join(dataDir, "nope.service"), User: serviceUser, UserCreated: true, UnitSHA256: "x"}
	for i := 0; i < 25; i++ {
		rec.add(recordEntry{Time: time.Now(), Action: actionReinstall, To: "0.9.1", Changed: []string{"listen"}, Note: strings.Repeat("n", i)})
	}
	if err := rec.save(); err != nil {
		t.Fatal(err)
	}
	got, err := loadRecord()
	if err != nil || got.DataDir != dataDir || !got.UserCreated || len(got.History) != keepHistory || len(got.History[0].Note) != 5 {
		t.Fatalf("%+v %v", got, err)
	}
	if fi, _ := os.Stat(recordPath); fi.Mode().Perm() != 0o644 {
		t.Fatal("安装记录应所有用户可读")
	}
	if defaultDataDir() != dataDir {
		t.Fatalf("没写 -data 时应用安装记录里的数据目录，得到 %s", defaultDataDir())
	}
	t.Setenv("WEBSSH_RELAY_DATA", "/somewhere/else")
	if defaultDataDir() != "/somewhere/else" {
		t.Fatal("环境变量应优先于安装记录")
	}
	if err := installInfo(&sb, false); err != nil || !strings.Contains(sb.String(), dataDir) || !strings.Contains(sb.String(), "重新安装") {
		t.Fatalf("%v\n%s", err, sb.String())
	}
	sb.Reset()
	if err := installInfo(&sb, true); err != nil || !strings.Contains(sb.String(), `"dataDir"`) {
		t.Fatalf("%v\n%s", err, sb.String())
	}
}

// 安装时环境变量里的配置项不算数，并且要告诉用户。
func TestClearSettingEnv(t *testing.T) {
	clearEnv(t)
	t.Setenv("WEBSSH_RELAY_LISTEN", "0.0.0.0:1")
	t.Setenv("WEBSSH_RELAY_TOKEN", "env-token-0123456789abc")
	t.Setenv("WEBSSH_RELAY_DATA", "/keep")
	got := clearSettingEnv()
	if strings.Join(got, ",") != "WEBSSH_RELAY_LISTEN,WEBSSH_RELAY_TOKEN" || os.Getenv("WEBSSH_RELAY_LISTEN") != "" || os.Getenv("WEBSSH_RELAY_DATA") != "/keep" {
		t.Fatalf("%v", got)
	}
}

// 探测本机服务：监听所有网卡时连 127.0.0.1，绑了具体地址就连那个地址。
func TestProbeAddr(t *testing.T) {
	for in, want := range map[string]string{
		"0.0.0.0:8080": "127.0.0.1:8080", ":8080": "127.0.0.1:8080", "[::]:8080": "127.0.0.1:8080",
		"127.0.0.1:9000": "127.0.0.1:9000", "192.168.1.5:8080": "192.168.1.5:8080", "[::1]:8080": "[::1]:8080",
	} {
		if got, err := probeAddr(in); err != nil || got != want {
			t.Errorf("probeAddr(%q) = %q %v，应是 %q", in, got, err, want)
		}
	}
}
