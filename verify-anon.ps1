#Requires -Version 5.1
<#
.SYNOPSIS
    dualnic-bond の匿名化が効いているかを出口IPで検証します.

.DESCRIPTION
    ダイレクト(プロキシ経由なし)と dualnic-bond 経由で同じエコーURLを取得し、
    出口IPを比較します。両者が同じ場合は匿名化が効いていない(設定ミスか
    ホップ未接続)可能性が高いです。

    Tor経由ではサンプルごとに出口IPが変わるのが正常です(-Samples 2 で確認)。
    ループバックだけの検査用チェーンでは両者が同じアドレスになります
    (出口がこのマシンなので)。その場合はTor/VPN経路で再実行してください。

.PARAMETER ProxyAddr
    dualnic-bond の待ち受けアドレス(既定 127.0.0.1:3128).

.PARAMETER EchoUrl
    自分の外向けIPを返すURL(既定 https://api.ipify.org).

.PARAMETER Samples
    プロキシ経由の取得回数(既定 2). Torの出口ローテーション確認用.

.EXAMPLE
    .\verify-anon.ps1
.EXAMPLE
    .\verify-anon.ps1 -ProxyAddr 127.0.0.1:13128 -Samples 3
#>
[CmdletBinding()]
param(
    [string]$ProxyAddr = "127.0.0.1:3128",
    [string]$EchoUrl = "https://api.ipify.org",
    [int]$Samples = 2
)

$ErrorActionPreference = "Stop"

function Get-ExitIp {
    # switch で判定する(string にして $false を渡すと "False"(非空)=真になり、
    # direct サンプルまでプロキシ経路になってしまう)
    param([switch]$ViaProxy)
    if ($ViaProxy) {
        $curlArgs = @("-s", "--max-time", "20", "-x", "http://$ProxyAddr", $EchoUrl)
    }
    else {
        $curlArgs = @("-s", "--max-time", "20", $EchoUrl)
    }
    $out = & curl.exe @curlArgs 2>$null
    if ($LASTEXITCODE -ne 0 -or -not $out) {
        $via = if ($ViaProxy) { "proxy $ProxyAddr" } else { "direct" }
        throw "request failed (curl exit $LASTEXITCODE) via $via"
    }
    return ($out | Out-String).Trim()
}

$direct = Get-ExitIp
$proxyIps = @()
for ($i = 1; $i -le $Samples; $i++) {
    $proxyIps += Get-ExitIp -ViaProxy
}

Write-Host "direct ip      : $direct"
for ($i = 0; $i -lt $proxyIps.Count; $i++) {
    Write-Host ("proxy ip #{0}   : {1}" -f ($i + 1), $proxyIps[$i])
}

$verdict = "FAIL"
$note = ""
if ($proxyIps | Where-Object { $_ -eq $direct }) {
    $note = "proxy exit equals the direct exit: anonymity is NOT in effect. Check -plan output."
}
elseif (($proxyIps | Select-Object -Unique).Count -gt 1) {
    $verdict = "OK"
    $note = "exit rotates per connection (Tor-like). Direct exit differs from every proxy exit."
}
else {
    $verdict = "OK"
    $note = "proxy exit differs from direct. Same exit every sample (VPN-like / sticky exit)."
}

Write-Host "result         : $verdict"
Write-Host "note           : $note"
if ($verdict -eq "FAIL") { exit 1 }
exit 0