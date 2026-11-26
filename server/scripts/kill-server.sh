#!/usr/bin/env bash
# 终止 RidgeRiceTalk 服务端进程（跨平台）
#
# 支持：macOS、Linux、Windows Git Bash / MSYS2 / Cygwin
#
# 清理纪律（CLEAN-GUARD / task-196）：
#   只允许按「明确 PID」或「可执行文件绝对路径精确匹配」停进程。
#   禁止 taskkill 的 /IM（镜像名）与 Get-Process 的 -Name（按镜像名） —— Windows 对镜像名大小写不敏感，
#   客户端 RidgeRiceTalk.exe 与服务端 ridgericetalk.exe 会被混在一起
#   （2026-11-04 t46 即因此误杀服务端，Last Result=1）。
#
# 用法：
#   bash kill-server.sh                                  # 停掉 server/ 目录内的 ridgericetalk*.exe 实例
#   bash kill-server.sh --exe /path/to/ridgericetalk.exe # 停指定可执行文件（可重复）
#   bash kill-server.sh --pid 1234 5678                  # 只停明确 PID
set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEFAULT_SERVER_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

PIDS=()
EXES=()

while [[ $# -gt 0 ]]; do
    case "$1" in
        --exe)
            [ -n "${2:-}" ] || { echo "[cleanup] --exe needs a path" >&2; exit 2; }
            EXES+=("$2"); shift 2 ;;
        --pid)
            shift
            while [[ $# -gt 0 && "$1" != --* ]]; do PIDS+=("$1"); shift; done ;;
        -h|--help)
            sed -n '2,22p' "${BASH_SOURCE[0]}"; exit 0 ;;
        *)
            echo "[cleanup] unknown argument: $1" >&2; exit 2 ;;
    esac
done

if [[ ${#EXES[@]} -eq 0 ]]; then
    shopt -s nullglob
    for f in "$DEFAULT_SERVER_DIR"/ridgericetalk*.exe; do EXES+=("$f"); done
    shopt -u nullglob
fi

echo "[cleanup] exe targets: ${EXES[*]:-<none>}"
echo "[cleanup] explicit pids: ${PIDS[*]:-<none>}"

stop_windows() {
    local ps_exes="" ps_pids=""
    local e
    for e in "${EXES[@]}"; do
        # 转为 Windows 绝对路径，便于与 ExecutablePath 做全路径比较
        local w
        w="$(cygpath -w "$e" 2>/dev/null || echo "$e")"
            # 裸路径直接拼进环境变量；不要加引号（PS 侧按逗号 split，引号会成为路径的一部分）
        ps_exes+="$w,"
    done
    for e in "${PIDS[@]}"; do ps_pids+="${e},"; done
    ps_exes="${ps_exes%,}"
    ps_pids="${ps_pids%,}"

    RRT_STOP_EXES="$ps_exes" RRT_STOP_PIDS="$ps_pids" powershell -NoProfile -Command '
$ErrorActionPreference = "Continue"
$targets = @()
if ($env:RRT_STOP_EXES) { $targets = $env:RRT_STOP_EXES.Split(",") | Where-Object { $_ } }
$pids = @()
if ($env:RRT_STOP_PIDS) { $pids = $env:RRT_STOP_PIDS.Split(",") | ForEach-Object { [int]$_ } }
$procs = Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath }
$hit = @()
foreach ($p in $procs) {
    $isTarget = $false
    foreach ($t in $targets) { if ([string]::Equals($p.ExecutablePath, $t, [System.StringComparison]::OrdinalIgnoreCase)) { $isTarget = $true } }
    if ($pids -contains [int]$p.ProcessId) { $isTarget = $true }
    if ($isTarget) { $hit += $p }
}
$left = 0
foreach ($p in $hit) {
    Write-Host ("[cleanup] stop pid={0} path={1}" -f $p.ProcessId, $p.ExecutablePath)
    try { Stop-Process -Id ([int]$p.ProcessId) -Force -ErrorAction Stop } catch { $left++ }
}
Start-Sleep -Milliseconds 800
$remain = @()
foreach ($p in (Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath })) {
    foreach ($t in $targets) { if ([string]::Equals($p.ExecutablePath, $t, [System.StringComparison]::OrdinalIgnoreCase)) { $remain += $p } }
}
Write-Host ("[cleanup] targets_matched={0} remaining={1}" -f $hit.Count, $remain.Count)
foreach ($p in $remain) { Write-Host ("[cleanup] REMAINING pid={0} path={1}" -f $p.ProcessId, $p.ExecutablePath) }
if ($remain.Count -gt 0) { exit 1 }
exit 0
'
}

stop_posix() {
    local e
    for e in "${PIDS[@]}"; do
        kill -TERM "$e" 2>/dev/null || true
    done
    for e in "${EXES[@]}"; do
        # 只匹配完整可执行文件路径（不是进程名前缀）
        pkill -TERM -f -- "$e" 2>/dev/null || true
    done
    sleep 2
    for e in "${PIDS[@]}"; do
        kill -KILL "$e" 2>/dev/null || true
    done
    for e in "${EXES[@]}"; do
        pkill -KILL -f -- "$e" 2>/dev/null || true
    done
    sleep 1
    local remaining=0
    for e in "${EXES[@]}"; do
        if pgrep -f -- "$e" >/dev/null 2>&1; then remaining=$((remaining + 1)); fi
    done
    echo "[cleanup] remaining target exes: $remaining"
    [[ "$remaining" -eq 0 ]]
}

OS="$(uname -s)"
case "$OS" in
    MINGW*|MSYS*|CYGWIN*|Windows_NT)
        stop_windows ;;
    *)
        if ! command -v pkill &>/dev/null; then
            echo "[cleanup] WARNING: pkill not found; stop the process by explicit PID instead" >&2
            exit 2
        fi
        stop_posix ;;
esac

echo "[cleanup] Done. RidgeRiceTalk server process(es) stopped by PID / exact path."
