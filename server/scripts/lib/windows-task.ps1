# RidgeRiceTalk Windows scheduled-task hardening library (DEPLOY-2)
# ---------------------------------------------------------------
# Background: Windows Task Scheduler defaults ExecutionTimeLimit to PT72H.
# A long-running server registered as a scheduled task therefore gets
# terminated exactly 72 hours after start (observed on t46 on 2026-11-04:
# Last Result = 0x41306 / log shows "signal": "terminated").
#
# This library provides the single source of truth for:
#   New-RidgeTalkTaskSettings      settings object with ExecutionTimeLimit=PT0S
#                                  + battery switches + restart policy
#   New-RidgeTalkHeadlessLauncher write start-server-headless.cmd (no window)
#   Get-RidgeTalkTaskInfo          read current task settings (read only)
#   Test-RidgeTalkTaskLimitOk      decide whether the 72h limit is released
#   Resolve-RidgeTalkTaskLauncherPath
#                                  parse the launcher path out of an existing
#                                  task action (used by -Repair so unattended
#                                  runs never prompt for -LauncherPath)
#   Register-RidgeTalkTask         create / idempotently update (never restart
#                                  the running service; never recreate task)
#   Test-RidgeTalkTaskGate         deploy gate decision (Ok/Message)
#
# Compatible with Windows PowerShell 5.1. This file is ASCII-only on purpose:
# PS 5.1 decodes BOM-less UTF-8 as ANSI and mangles non-ASCII strings.

function New-RidgeTalkTaskSettings {
    [CmdletBinding()]
    param()

    $restartInterval = New-TimeSpan -Minutes 1
    $settings = New-ScheduledTaskSettingsSet `
        -ExecutionTimeLimit ([TimeSpan]::Zero) `
        -AllowStartIfOnBatteries `
        -DontStopIfGoingOnBatteries `
        -MultipleInstances IgnoreNew `
        -RestartCount 3 `
        -RestartInterval $restartInterval `
        -StartWhenAvailable
    return $settings
}

function New-RidgeTalkHeadlessLauncher {
    [CmdletBinding()]
    param(
        [Parameter(Mandatory)][string]$ServerDir,
        [Parameter(Mandatory)][string]$LogDir,
        [Parameter(Mandatory)][string]$LauncherPath
    )

    $logFile = Join-Path $LogDir 'server-stdout.log'
    $lines = @(
        '@echo off',
        'chcp 65001 >nul',
        ('cd /d "{0}"' -f $ServerDir),
        ('if not exist "{0}" mkdir "{0}"' -f $LogDir),
        ('ridgericetalk.exe >> "{0}" 2>&1' -f $logFile)
    )
    # ASCII keeps cmd.exe free of BOM-related "first command not recognized" issues
    Set-Content -LiteralPath $LauncherPath -Value ($lines -join "`r`n") -Encoding ASCII
    return $LauncherPath
}

function Get-RidgeTalkTaskInfo {
    [CmdletBinding()]
    param([Parameter(Mandatory)][string]$TaskName)

    $task = $null
    try { $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction Stop } catch { $task = $null }
    if (-not $task) {
        return [pscustomobject]@{ Exists = $false; TaskName = $TaskName }
    }

    $s = $task.Settings
    $actionText = @($task.Actions | ForEach-Object {
        ("{0} {1}" -f [string]$_.Execute, [string]$_.Arguments).Trim()
    }) -join ' || '
    $triggerText = @($task.Triggers | ForEach-Object {
        ([string]$_.CimClass.CimClassName).Replace('MSFT_Task', '').Replace('Trigger', '')
    }) -join ','

    return [pscustomobject]@{
        Exists                     = $true
        TaskName                   = $TaskName
        State                      = [string]$task.State
        ExecutionTimeLimit         = [string]$s.ExecutionTimeLimit
        DisallowStartIfOnBatteries = [bool]$s.DisallowStartIfOnBatteries
        StopIfGoingOnBatteries     = [bool]$s.StopIfGoingOnBatteries
        MultipleInstances          = [string]$s.MultipleInstances
        Principal                  = [string]$task.Principal.UserId
        Trigger                    = $triggerText
        Action                     = $actionText
    }
}

function Test-RidgeTalkTaskLimitOk {
    [CmdletBinding()]
    param([Parameter(Mandatory)]$Info)

    if (-not $Info.Exists) { return $false }
    $limit = [string]$Info.ExecutionTimeLimit
    if ([string]::IsNullOrWhiteSpace($limit)) { return $true }
    return ($limit -eq 'PT0S' -or $limit -eq '00:00:00')
}

function Resolve-RidgeTalkTaskLauncherPath {
    [CmdletBinding()]
    param([Parameter(Mandatory)][string]$TaskName)

    $task = $null
    try { $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction Stop } catch { $task = $null }
    if (-not $task) {
        throw ("cannot resolve -LauncherPath: scheduled task '{0}' not found; pass -LauncherPath explicitly" -f $TaskName)
    }

    $actions = @($task.Actions)
    if ($actions.Count -eq 0) {
        throw ("cannot resolve -LauncherPath: scheduled task '{0}' has no actions; pass -LauncherPath explicitly" -f $TaskName)
    }
    $raw = [string]$actions[0].Arguments
    if ([string]::IsNullOrWhiteSpace($raw)) {
        throw ("cannot resolve -LauncherPath: scheduled task '{0}' action has no arguments; pass -LauncherPath explicitly" -f $TaskName)
    }

    # Existing action looks like: cmd.exe /c "D:\RidgeRiceTalk\start-server-headless.cmd"
    $text = $raw.Trim()
    if ($text -match '^(?i)cmd(\.exe)?\s+') { $text = ($text -replace '^(?i)cmd(\.exe)?\s+', '') }
    if ($text -match '^(?i)/c\s+') { $text = ($text -replace '^(?i)/c\s+', '') }
    $text = $text.Trim()
    if ($text.StartsWith('"')) {
        $end = $text.IndexOf('"', 1)
        if ($end -gt 1) { $text = $text.Substring(1, $end - 1) }
    }
    $text = $text.Trim()
    if ([string]::IsNullOrWhiteSpace($text)) {
        throw ("cannot resolve -LauncherPath: scheduled task '{0}' action arguments could not be parsed ({1}); pass -LauncherPath explicitly" -f $TaskName, $raw)
    }
    return $text
}

function Register-RidgeTalkTask {
    [CmdletBinding()]
    param(
        [Parameter(Mandatory)][string]$TaskName,
        [string]$LauncherPath,
        [string]$TaskUser = 'SYSTEM',
        [switch]$Repair,
        [switch]$Plan
    )

    if ([string]::IsNullOrWhiteSpace($LauncherPath)) {
        if ($Repair) {
            # Unattended safety: never let PowerShell prompt for a mandatory
            # parameter (a prompt would hang WinRM / CI deployments forever).
            $LauncherPath = Resolve-RidgeTalkTaskLauncherPath -TaskName $TaskName
        } else {
            throw '-LauncherPath is required when -Repair is not specified'
        }
    }

    if (-not $Plan -and -not (Test-Path -LiteralPath $LauncherPath)) {
        throw "headless launcher not found: $LauncherPath"
    }

    $action = New-ScheduledTaskAction -Execute 'cmd.exe' -Argument ('/c "{0}"' -f $LauncherPath)
    $settings = New-RidgeTalkTaskSettings
    if ($TaskUser -ieq 'SYSTEM') {
        $trigger = New-ScheduledTaskTrigger -AtStartup
        $principal = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
    } else {
        # Non-SYSTEM accounts cannot register an AtStartup task non-elevated; use AtLogOn instead.
        # This path also makes the hardening testable on a workstation without admin rights.
        $trigger = New-ScheduledTaskTrigger -AtLogOn -User $TaskUser
        $principal = New-ScheduledTaskPrincipal -UserId $TaskUser -LogonType Interactive -RunLevel Limited
    }

    $before = Get-RidgeTalkTaskInfo -TaskName $TaskName
    $result = [pscustomobject]@{
        TaskName                 = $TaskName
        Existed                  = [bool]$before.Exists
        Created                  = $false
        Updated                  = $false
        Planned                  = [bool]$Plan
        BeforeExecutionTimeLimit = $(if ($before.Exists) { [string]$before.ExecutionTimeLimit } else { '' })
        AfterExecutionTimeLimit  = ''
        Action                   = ('cmd.exe /c "{0}"' -f $LauncherPath)
    }

    if ($Plan) {
        $result.AfterExecutionTimeLimit = 'PT0S (planned)'
        return $result
    }

    if ($before.Exists) {
        if ($Repair) {
            # Update settings/action in place: do NOT stop or restart the running instance.
            Set-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger `
                -Settings $settings -Principal $principal | Out-Null
            $result.Updated = $true
        }
    } else {
        Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger `
            -Settings $settings -Principal $principal | Out-Null
        $result.Created = $true
    }

    $after = Get-RidgeTalkTaskInfo -TaskName $TaskName
    $result.AfterExecutionTimeLimit = [string]$after.ExecutionTimeLimit
    return $result
}

function Test-RidgeTalkTaskGate {
    [CmdletBinding()]
    param([Parameter(Mandatory)][string]$TaskName)

    $info = Get-RidgeTalkTaskInfo -TaskName $TaskName
    if (-not $info.Exists) {
        return [pscustomobject]@{
            Ok      = $true
            Skipped = $true
            Info    = $info
            Message = ("task '{0}' not present; gate skipped (no scheduled-task deployment)" -f $TaskName)
        }
    }
    if (Test-RidgeTalkTaskLimitOk -Info $info) {
        return [pscustomobject]@{
            Ok      = $true
            Skipped = $false
            Info    = $info
            Message = ("task '{0}' ExecutionTimeLimit={1} OK" -f $TaskName, $info.ExecutionTimeLimit)
        }
    }
    return [pscustomobject]@{
        Ok      = $false
        Skipped = $false
        Info    = $info
        Message = ("task '{0}' ExecutionTimeLimit={1} violates DEPLOY-2 (must be PT0S); fix: re-run deploy-windows.ps1 -InstallTask" -f $TaskName, $info.ExecutionTimeLimit)
    }
}
