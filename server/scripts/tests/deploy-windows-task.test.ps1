# DEPLOY-2 gate test: Windows scheduled task must not carry the default PT72H limit.
# ---------------------------------------------------------------
# Usage (Windows PowerShell 5.1):
#   powershell -NoProfile -ExecutionPolicy Bypass -File tests/deploy-windows-task.test.ps1
#   powershell -NoProfile -ExecutionPolicy Bypass -File tests/deploy-windows-task.test.ps1 -TaskName MyTask
#   powershell -NoProfile -ExecutionPolicy Bypass -File tests/deploy-windows-task.test.ps1 -SkipLive
#
# What it proves:
#   1. deploy-windows.ps1 + lib/windows-task.ps1 parse cleanly (PS 5.1 parser)
#   2. lib functions produce a settings object with ExecutionTimeLimit=PT0S,
#      battery switches off, IgnoreNew and restart policy
#   3. source wiring: -InstallTask / -TaskUser / Register-RidgeTalkTask / gate present
#   4. live assertion (default): if the task exists, Get-ScheduledTask must report
#      ExecutionTimeLimit=PT0S; otherwise FAIL with the exact fix command.
#
# ASCII only + no admin required (live registration is exercised by deploy-windows.ps1).

[CmdletBinding()]
param(
    [string]$TaskName = 'RidgeRiceTalk-Server',
    [switch]$SkipLive
)

$ErrorActionPreference = 'Stop'
$scriptDir = $PSScriptRoot
$scriptsRoot = Split-Path -Parent $scriptDir
$deployScript = Join-Path $scriptsRoot 'deploy-windows.ps1'
$taskLib = Join-Path $scriptsRoot 'lib\windows-task.ps1'

$PASS = 0
$FAIL = 0
function Ok($m) { Write-Host ("  ok  - {0}" -f $m); $script:PASS++ }
function Bad($m) { Write-Host ("  FAIL- {0}" -f $m); $script:FAIL++ }
function Hdr($m) { Write-Host ("== {0} ==" -f $m) }

function Assert-Parse($path, $label) {
    $errors = $null
    $null = [System.Management.Automation.Language.Parser]::ParseFile($path, [ref]$null, [ref]$errors)
    if ($errors -and $errors.Count -gt 0) {
        Bad ("{0} 解析失败（{1} 处）：{2}" -f $label, $errors.Count, $errors[0].Message)
    } else {
        Ok ("{0} 解析通过（PS 5.1 parser）" -f $label)
    }
}

function Assert-FileHas($path, $pattern, $label) {
    $text = Get-Content -LiteralPath $path -Raw
    if ($text -match $pattern) { Ok $label } else { Bad ("{0}（未匹配：{1}）" -f $label, $pattern) }
}

Hdr '1. 语法解析'
Assert-Parse $deployScript 'deploy-windows.ps1'
Assert-Parse $taskLib 'lib\windows-task.ps1'

Hdr '2. 加固库功能（无需管理员）'
# Copy lib to a local temp dir: dot-sourcing from UNC may be blocked by execution policy.
$tempDir = Join-Path ([IO.Path]::GetTempPath()) ('rrt-deploy2-' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tempDir -Force | Out-Null
try {
    $tempLib = Join-Path $tempDir 'windows-task.ps1'
    Copy-Item -LiteralPath $taskLib -Destination $tempLib
    . $tempLib

    $s = New-RidgeTalkTaskSettings
    $limit = [string]$s.ExecutionTimeLimit
    if ($limit -eq 'PT0S' -or $limit -eq '00:00:00') { Ok ("settings.ExecutionTimeLimit={0}（已解除 72h 上限）" -f $limit) }
    else { Bad ("settings.ExecutionTimeLimit={0}（必须为 PT0S）" -f $limit) }
    if ([bool]$s.DisallowStartIfOnBatteries -eq $false) { Ok 'settings.DisallowStartIfOnBatteries=False' } else { Bad 'settings.DisallowStartIfOnBatteries 应为 False' }
    if ([bool]$s.StopIfGoingOnBatteries -eq $false) { Ok 'settings.StopIfGoingOnBatteries=False' } else { Bad 'settings.StopIfGoingOnBatteries 应为 False' }
    if ([string]$s.MultipleInstances -eq 'IgnoreNew') { Ok 'settings.MultipleInstances=IgnoreNew' } else { Bad 'settings.MultipleInstances 应为 IgnoreNew' }
    if ([int]$s.RestartCount -eq 3) { Ok 'settings.RestartCount=3' } else { Bad 'settings.RestartCount 应为 3' }

    $fakeOk = [pscustomobject]@{ Exists = $true; ExecutionTimeLimit = 'PT0S' }
    $fakeBad = [pscustomobject]@{ Exists = $true; ExecutionTimeLimit = 'PT72H' }
    $fakeNone = [pscustomobject]@{ Exists = $false }
    if (Test-RidgeTalkTaskLimitOk -Info $fakeOk) { Ok 'limit 判定: PT0S 通过' } else { Bad 'limit 判定: PT0S 应通过' }
    if (-not (Test-RidgeTalkTaskLimitOk -Info $fakeBad)) { Ok 'limit 判定: PT72H 拒绝' } else { Bad 'limit 判定: PT72H 应拒绝' }
    if (-not (Test-RidgeTalkTaskLimitOk -Info $fakeNone)) { Ok 'limit 判定: 任务不存在返回 false' } else { Bad 'limit 判定: 任务不存在应 false' }

    $gateMissing = Test-RidgeTalkTaskGate -TaskName ('RRT-DEPLOY2-NOSUCH-' + [Guid]::NewGuid().ToString('N'))
    if (([bool]$gateMissing.Ok -eq $true) -and ([bool]$gateMissing.Skipped -eq $true)) { Ok '门禁: 任务不存在 → 跳过（不阻断非计划任务部署）' }
    else { Bad '门禁: 任务不存在应 Ok=True/Skipped=True' }

    $launcher = Join-Path $tempDir 'start-server-headless.cmd'
    $null = New-RidgeTalkHeadlessLauncher -ServerDir 'C:\RidgeRiceTalk\server' -LogDir 'C:\RidgeRiceTalk\logs' -LauncherPath $launcher
    $launcherText = Get-Content -LiteralPath $launcher -Raw
    if ($launcherText -match 'cd /d "C:\\RidgeRiceTalk\\server"') { Ok '无窗口启动器: cd /d 部署 server 目录' } else { Bad '无窗口启动器: 缺 cd /d' }
    if ($launcherText -match 'ridgericetalk\.exe >> "C:\\RidgeRiceTalk\\logs\\server-stdout\.log" 2>&1') { Ok '无窗口启动器: 日志重定向到 logs\server-stdout.log' }
    else { Bad '无窗口启动器: 缺日志重定向' }

    $plan = Register-RidgeTalkTask -TaskName 'RRT-DEPLOY2-PLAN' -LauncherPath $launcher -Plan
    if ([bool]$plan.Planned -eq $true -and ([string]$plan.AfterExecutionTimeLimit -like 'PT0S*')) { Ok '注册计划: -Plan 输出 PT0S 计划且不落盘' }
    else { Bad ('注册计划: -Plan 输出异常（Planned={0} After={1}）' -f $plan.Planned, $plan.AfterExecutionTimeLimit) }

    # DEPLOY-2 improvement: -Repair must resolve -LauncherPath from the existing
    # task action instead of prompting (a prompt hangs WinRM/CI runs forever).
    $repairTaskName = 'RRT-DEPLOY2-REPAIR-' + [Guid]::NewGuid().ToString('N')
    try {
        $repairLauncher = Join-Path $tempDir 'start-server-headless-repair.cmd'
        $null = New-RidgeTalkHeadlessLauncher -ServerDir 'C:\RidgeRiceTalk\server' -LogDir 'C:\RidgeRiceTalk\logs' -LauncherPath $repairLauncher
        $null = Register-RidgeTalkTask -TaskName $repairTaskName -LauncherPath $repairLauncher -TaskUser $env:USERNAME
        $repaired = Register-RidgeTalkTask -TaskName $repairTaskName -TaskUser $env:USERNAME -Repair
        if ([bool]$repaired.Updated -eq $true) { Ok '-Repair 未传 -LauncherPath：就地更新成功（无交互提示）' }
        else { Bad ('-Repair 未传 -LauncherPath：应 Updated=True（实际 {0}）' -f $repaired.Updated) }
        if ([string]$repaired.Action -eq ('cmd.exe /c "{0}"' -f $repairLauncher)) { Ok '-Repair 解析出的启动器路径与现有任务动作一致' }
        else { Bad ('-Repair 解析路径不一致（实际 {0}）' -f $repaired.Action) }
    } catch {
        Bad ('-Repair 未传 -LauncherPath 抛异常：{0}' -f $_.Exception.Message)
    } finally {
        try { Unregister-ScheduledTask -TaskName $repairTaskName -Confirm:$false -ErrorAction Stop } catch { }
    }

    # Negative 1: -Repair against a missing task must throw a clear error, never prompt.
    $missingTaskName = 'RRT-DEPLOY2-NOSUCH-' + [Guid]::NewGuid().ToString('N')
    $threw = $false
    $errMsg = ''
    try { $null = Register-RidgeTalkTask -TaskName $missingTaskName -Repair } catch { $threw = $true; $errMsg = $_.Exception.Message }
    if ($threw -and $errMsg -match 'LauncherPath') { Ok '-Repair 指向不存在任务：抛出明确错误（不提示、不挂起）' }
    else { Bad ('-Repair 指向不存在任务：应 throw 含 LauncherPath 的错误（threw={0} msg={1}）' -f $threw, $errMsg) }

    # Negative 2: no -LauncherPath and no -Repair must fail fast instead of prompting.
    $threwNoRepair = $false
    $errNoRepair = ''
    try { $null = Register-RidgeTalkTask -TaskName 'RRT-DEPLOY2-NOPATH' } catch { $threwNoRepair = $true; $errNoRepair = $_.Exception.Message }
    if ($threwNoRepair -and $errNoRepair -match 'LauncherPath is required') { Ok '未传 -LauncherPath 且非 -Repair：立即抛错（不提示）' }
    else { Bad ('未传 -LauncherPath 且非 -Repair：应 throw LauncherPath is required（threw={0} msg={1}）' -f $threwNoRepair, $errNoRepair) }
} finally {
    Remove-Item -LiteralPath $tempDir -Recurse -Force -ErrorAction SilentlyContinue
}

Hdr '3. 源码接线（静态断言）'
Assert-FileHas $deployScript '\[switch\]\$InstallTask' 'deploy-windows.ps1 暴露 -InstallTask'
Assert-FileHas $deployScript '\[string\]\$TaskName = "RidgeRiceTalk-Server"' 'deploy-windows.ps1 默认任务名 RidgeRiceTalk-Server'
Assert-FileHas $deployScript 'Register-RidgeTalkTask -TaskName \$TaskName' 'deploy-windows.ps1 调用 Register-RidgeTalkTask'
Assert-FileHas $deployScript 'Test-RidgeTalkTaskGate -TaskName \$TaskName' 'deploy-windows.ps1 调用部署门禁 Test-RidgeTalkTaskGate'
Assert-FileHas $deployScript 'start-server-headless\.cmd' 'deploy-windows.ps1 生成无窗口启动器'
Assert-FileHas $taskLib 'ExecutionTimeLimit \(\[TimeSpan\]::Zero\)' '加固库显式 ExecutionTimeLimit=[TimeSpan]::Zero'
Assert-FileHas $taskLib '-DontStopIfGoingOnBatteries' '加固库关闭电池停止'
Assert-FileHas $taskLib '-AllowStartIfOnBatteries' '加固库允许电池启动'
Assert-FileHas $taskLib 'Set-ScheduledTask' '加固库用 Set-ScheduledTask 幂等更新（不重建）'
Assert-FileHas $taskLib 'Resolve-RidgeTalkTaskLauncherPath' '加固库提供 -Repair 路径解析函数（避免交互提示）'
Assert-FileHas $taskLib 'Test-RidgeTalkTaskGate' '加固库提供门禁函数'

Hdr '4. 在线断言（Get-ScheduledTask）'
if ($SkipLive) {
    Write-Host '  skip- 指定 -SkipLive，跳过在线断言'
} else {
    $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    if (-not $task) {
        Write-Host ("  skip- 任务 '{0}' 不存在（本机未用计划任务部署）；如需覆盖注册路径请加 -InstallTask 运行 deploy-windows.ps1" -f $TaskName)
    } else {
        $liveLimit = [string]$task.Settings.ExecutionTimeLimit
        if ($liveLimit -eq 'PT0S' -or $liveLimit -eq '00:00:00') {
            Ok ("任务 '{0}' ExecutionTimeLimit={1}（已解除 72h 上限）" -f $TaskName, $liveLimit)
        } else {
            Bad ("任务 '{0}' ExecutionTimeLimit={1}（违反 DEPLOY-2；修复：deploy-windows.ps1 -InstallTask）" -f $TaskName, $liveLimit)
        }
    }
}

Write-Host ''
Write-Host ("PASS={0} FAIL={1}" -f $PASS, $FAIL)
if ($FAIL -gt 0) { exit 1 }
exit 0
