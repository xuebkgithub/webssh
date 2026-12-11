#!/bin/sh
# 先关掉 xtrace：sh -x 会把令牌打到标准错误。
case $- in *x*) set +x ;; esac
# WebSSH 远程客户端的一行安装脚本（Linux、macOS，POSIX sh）。
#
#   curl -fsSL https://github.com/xuebkgithub/webssh/releases/latest/download/install.sh | sh -s -- [选项]
#
# 选项
#   --mirror 前缀    加速前缀，可多次；下载地址是 前缀 + 原始地址，按给出的顺序试，最后直连
#   --proxy 代理     下载用的代理（curl -x / wget 的 http(s)_proxy），也写入客户端的 update-proxy
#   --agent 地址     加入时使用的 Agent 直连地址 主机:端口
#   --token 令牌     客户端令牌；推荐改用环境变量 WEBSSH_CLIENT_TOKEN，避免出现在命令历史和进程列表里
#   --base 发布源    发布文件所在的地址，默认 GitHub 最新版本；测试和自建源用
#   --version x.y.z  指定版本，等价于 --base .../releases/download/vx.y.z
#
# 退出码：0 成功，1 校验或下载失败，2 参数错误。
#
# 信任：脚本只核对版本清单（manifest.json）里的 SHA-256 摘要，不验证清单的 Ed25519 签名
# （shell 里没有可靠的验签工具）；签名由装好的程序在之后的 update 里校验。清单和程序来自
# 同一个来源，直连 GitHub 时有 TLS 保护；经第三方加速前缀时摘要只能防损坏，防不了有意篡改。
# 令牌只经标准输入交给 join，不出现在命令行参数里，脚本不回显、不落盘。
#
# WEBSSH_INSTALL_SUDO 仅供测试：覆盖 Linux 非 root 时用的提权命令（默认 sudo，设为空表示不用）。

usage() {
    cat <<'USAGE'
用法: install.sh [--mirror 前缀]... [--proxy 代理] [--agent 地址] [--token 令牌] [--base 发布源] [--version x.y.z]
令牌也可用环境变量 WEBSSH_CLIENT_TOKEN（推荐）。退出码：0 成功，1 校验或下载失败，2 参数错误。
USAGE
}

die_arg() {
    echo "参数错误: $1" >&2
    exit 2
}

# 整个脚本放在 main 里，最后才调用：curl | sh 被截断时不会执行半截脚本。
main() {
    DEFAULT_BASE="https://github.com/xuebkgithub/webssh/releases/latest/download"
    RELEASE_ROOT="https://github.com/xuebkgithub/webssh/releases/download"

    mirrors=""
    proxy=""
    agent=""
    token="${WEBSSH_CLIENT_TOKEN:-}"
    base=""
    version=""
    used_mirror=""

    while [ $# -gt 0 ]; do
        case "$1" in
        --mirror | --proxy | --agent | --token | --base | --version)
            [ $# -ge 2 ] || die_arg "$1 需要一个值"
            [ -n "$2" ] || die_arg "$1 的值不能为空"
            case "$1" in
            --mirror) mirrors="$mirrors
$2" ;;
            --proxy) proxy="$2" ;;
            --agent) agent="$2" ;;
            --token)
                token="$2"
                echo "警告: --token 的值会出现在进程列表里，用环境变量 WEBSSH_CLIENT_TOKEN 或标准输入更安全" >&2
                ;;
            --base) base="$2" ;;
            --version) version="$2" ;;
            esac
            shift 2
            ;;
        -h | --help)
            usage
            exit 0
            ;;
        *) die_arg "未知选项 $1" ;;
        esac
    done

    if [ -n "$version" ]; then
        [ -z "$base" ] || die_arg "--version 和 --base 不能同时使用"
        case "$version" in
        *[!0-9.]* | .* | *. | *..* | "") die_arg "--version 应为 主.次.修订 的形式" ;;
        esac
        base="$RELEASE_ROOT/v$version"
    fi
    [ -n "$base" ] || base="$DEFAULT_BASE"
    base="${base%/}"

    # 平台
    case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *)
        echo "不支持的系统 $(uname -s)，Windows 请用 install.ps1" >&2
        exit 1
        ;;
    esac
    case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *)
        echo "不支持的处理器架构 $(uname -m)" >&2
        exit 1
        ;;
    esac
    asset="webssh-client-$os-$arch"

    # 下载工具和摘要工具
    if command -v curl >/dev/null 2>&1; then
        fetcher=curl
    elif command -v wget >/dev/null 2>&1; then
        fetcher=wget
    else
        echo "需要 curl 或 wget" >&2
        exit 1
    fi
    if command -v sha256sum >/dev/null 2>&1; then
        sha256() { sha256sum "$1" | awk '{print $1}'; }
    elif command -v shasum >/dev/null 2>&1; then
        sha256() { shasum -a 256 "$1" | awk '{print $1}'; }
    else
        echo "需要 sha256sum 或 shasum 来校验下载的文件" >&2
        exit 1
    fi

    tmp="$(mktemp -d 2>/dev/null || mktemp -d -t webssh-install)" || {
        echo "无法创建临时目录" >&2
        exit 1
    }
    trap 'rm -rf "$tmp"' EXIT
    trap 'exit 1' HUP INT TERM

    # fetch URL 目标文件：成功返回 0。https:// 的地址只接受 https 的跳转；
    # URL 用 --url 或 -- 传入，以 - 开头的值不会被当成选项。
    fetch() {
        _https=""
        case "$1" in https://*) _https=yes ;; esac
        if [ "$fetcher" = curl ]; then
            set -- -fsSL --connect-timeout 15 --max-time 600 -o "$2" --url "$1"
            [ -z "$_https" ] || set -- --proto '=https' --proto-redir '=https' "$@"
            [ -z "$proxy" ] || set -- -x "$proxy" "$@"
            curl "$@"
        else
            set -- -q -T 30 -O "$2" -- "$1"
            if [ -n "$_https" ] && wget --help 2>&1 | grep -q -- --https-only; then
                set -- --https-only "$@"
            fi
            if [ -n "$proxy" ]; then
                http_proxy="$proxy" https_proxy="$proxy" wget "$@"
            else
                wget "$@"
            fi
        fi
    }

    # get 文件名 目标文件：先按顺序试各加速前缀，最后直连。
    get() {
        _name="$1"
        _dest="$2"
        _list="$mirrors
"
        while [ -n "$_list" ]; do
            _m="${_list%%
*}"
            _list="${_list#*
}"
            [ -n "$_m" ] || continue
            if fetch "$_m$base/$_name" "$_dest" && [ -s "$_dest" ]; then
                used_mirror=yes
                return 0
            fi
            echo "经加速前缀 $_m 下载 $_name 失败，换下一个" >&2
            rm -f "$_dest"
        done
        if fetch "$base/$_name" "$_dest" && [ -s "$_dest" ]; then
            return 0
        fi
        rm -f "$_dest"
        return 1
    }

    echo "下载版本清单 ..."
    get manifest.json "$tmp/manifest.json" || {
        echo "下载失败: manifest.json" >&2
        exit 1
    }
    want="$(awk -v n="\"$asset\":" '$1 == n { f = 1 } f && /"sha256"/ { gsub(/[",]/, "", $2); print $2; exit }' "$tmp/manifest.json")"
    case "$want" in
    "" | *[!0-9a-f]*)
        echo "校验失败: 版本清单里没有 $asset 的摘要" >&2
        exit 1
        ;;
    esac
    if [ "${#want}" -ne 64 ]; then
        echo "校验失败: 版本清单里 $asset 的摘要格式不对" >&2
        exit 1
    fi

    echo "下载 $asset ..."
    get "$asset" "$tmp/webssh-client" || {
        echo "下载失败: $asset" >&2
        exit 1
    }
    got="$(sha256 "$tmp/webssh-client")"
    if [ "$got" != "$want" ]; then
        echo "校验失败: $asset 的 SHA-256 与版本清单不符，已中止，没有安装任何文件" >&2
        exit 1
    fi
    echo "校验通过"
    if [ -n "$used_mirror" ]; then
        echo "警告: 经加速前缀下载，已按清单摘要校验；清单本身未签名校验，签名由安装后的 update 校验" >&2
    fi
    chmod 0755 "$tmp/webssh-client" || exit 1

    # Linux 非 root 时用 sudo；WEBSSH_INSTALL_SUDO 仅供测试覆盖。
    priv=""
    if [ "$os" = linux ] && [ "$(id -u)" != 0 ]; then
        priv="${WEBSSH_INSTALL_SUDO-sudo}"
    fi

    # shellcheck disable=SC2086
    $priv "$tmp/webssh-client" install </dev/null || {
        echo "安装失败" >&2
        exit 1
    }

    if [ -n "$proxy" ]; then
        # shellcheck disable=SC2086
        $priv "$tmp/webssh-client" config set update-proxy "$proxy" </dev/null ||
            echo "警告: 没能把代理写入客户端配置，之后的 update 需要自行设置 update-proxy" >&2
    fi

    if [ -n "$token" ]; then
        # 令牌只走标准输入：printf 是内建命令，令牌不出现在任何进程的参数里。
        if [ -n "$agent" ]; then
            printf '%s\n' "$token" | $priv "$tmp/webssh-client" join -agent "$agent" -
        else
            printf '%s\n' "$token" | $priv "$tmp/webssh-client" join -
        fi || {
            echo "客户端已安装，但加入 Agent 失败" >&2
            exit 1
        }
    fi
    echo "完成"
    exit 0
}

main "$@"
