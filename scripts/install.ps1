# WebSSH 远程客户端的一行安装脚本（Windows，PowerShell 5.1 及以上，需要管理员身份）。
#
#   $env:WEBSSH_CLIENT_TOKEN = '令牌'
#   irm https://github.com/xuebkgithub/webssh/releases/latest/download/install.ps1 | iex
#
# 带参数时先保存再运行：
#   .\install.ps1 -Mirror https://加速前缀/ -Proxy http://127.0.0.1:7890 -Agent 主机:端口
#
# 参数：-Mirror 加速前缀（可多个）、-Proxy 代理、-Agent Agent 直连地址、-Token 令牌（推荐用环境变量
# WEBSSH_CLIENT_TOKEN）、-Base 发布源（默认 GitHub 最新版本）。
# 退出码：0 成功，1 校验或下载失败，2 参数错误。
#
# 信任：只核对版本清单里的 SHA-256 摘要，不验证清单的 Ed25519 签名（由装好的程序在 update 时校验）。
# 清单和程序来自同一个来源；经第三方加速前缀时摘要只能防损坏，防不了有意篡改。
# 令牌只经标准输入交给 join，不出现在命令行参数里，不回显、不落盘。
[CmdletBinding()]
param(
    [string[]]$Mirror = @(),
    [string]$Proxy = '',
    [string]$Agent = '',
    [string]$Token = '',
    [string]$Base = 'https://github.com/xuebkgithub/webssh/releases/latest/download'
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12 -bor [Net.ServicePointManager]::SecurityProtocol

# 出错一律明确以退出码退出，不依赖 Write-Error 是否抛异常。
function Fail([string]$Msg, [int]$Code = 1) { [Console]::Error.WriteLine($Msg); exit $Code }
if (-not $Token) { $Token = $env:WEBSSH_CLIENT_TOKEN }
$Base = $Base.TrimEnd('/')

switch ($env:PROCESSOR_ARCHITECTURE) {
    'AMD64' { $arch = 'amd64' }
    'ARM64' { $arch = 'arm64' }
    default { Fail "不支持的处理器架构 $env:PROCESSOR_ARCHITECTURE" }
}
$asset = "webssh-client-windows-$arch.exe"
$tmp = Join-Path ([IO.Path]::GetTempPath()) ("webssh-install-" + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tmp | Out-Null

function Get-File([string]$Name, [string]$Dest) {
    $urls = @()
    foreach ($m in $Mirror) { if ($m) { $urls += "$m$Base/$Name" } }
    $urls += "$Base/$Name"
    foreach ($u in $urls) {
        try {
            $req = @{ Uri = $u; OutFile = $Dest; UseBasicParsing = $true }
            if ($Proxy) { $req.Proxy = $Proxy }
            Invoke-WebRequest @req
            if ((Get-Item $Dest).Length -gt 0) { return $true }
        } catch {
            Write-Host "下载失败 $u，换下一个"
        }
    }
    return $false
}

try {
    Write-Host '下载版本清单 ...'
    if (-not (Get-File 'manifest.json' "$tmp\manifest.json")) { Fail '下载失败: manifest.json' }
    $manifest = Get-Content -Raw "$tmp\manifest.json" | ConvertFrom-Json
    $entry = $manifest.files.$asset
    if (-not $entry -or $entry.sha256 -notmatch '^[0-9a-f]{64}$') {
        Fail "校验失败: 版本清单里没有 $asset 的有效摘要"
    }
    Write-Host "下载 $asset ..."
    $exe = "$tmp\webssh-client.exe"
    if (-not (Get-File $asset $exe)) { Fail "下载失败: $asset" }
    $got = (Get-FileHash -Algorithm SHA256 $exe).Hash.ToLower()
    if ($got -ne $entry.sha256) {
        Fail "校验失败: $asset 的 SHA-256 与版本清单不符，已中止，没有安装任何文件"
    }
    Write-Host '校验通过'

    & $exe install
    if ($LASTEXITCODE -ne 0) { Fail '安装失败' }
    if ($Proxy) {
        & $exe config set update-proxy $Proxy
        if ($LASTEXITCODE -ne 0) { Write-Warning '没能把代理写入客户端配置，之后的 update 需要自行设置 update-proxy' }
    }
    if ($Token) {
        $joinArgs = @()
        if ($Agent) { $joinArgs += @('-agent', $Agent) }
        $joinArgs += '-'
        $Token | & $exe join @joinArgs
        if ($LASTEXITCODE -ne 0) { Fail '客户端已安装，但加入 Agent 失败' }
    }
    Write-Host '完成'
} finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}
