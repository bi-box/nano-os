# NanoOS Windows Installer & Control Console (PowerShell 5.1+ / PowerShell 7+)
# One-Line Install:
#   irm https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.ps1 | iex
#
# Scripted Examples:
#   & ([scriptblock]::Create((irm https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.ps1))) -Yes -Port 8745
#   nos                  # open interactive control menu anytime after install
#   nos up | stop | restart | open | info | port 8080 | passwd | log | update | uninstall

param(
    [Parameter(Position = 0)]
    [string]$Action = "",

    [Parameter(Position = 1)]
    [string]$Arg1 = "",

    [int]$Port = 0,
    [string]$Listen = "",
    [string]$Dir = "",
    [string]$Data = "",
    [string]$Password = "",
    [string]$Version = "",
    [string]$Repo = "",
    [string]$Mirror = "",
    [string]$FromZip = "",
    [string]$FromDir = "",
    [switch]$Yes,
    [switch]$NoStart,
    [switch]$NoAutostart,
    [switch]$Purge,
    [switch]$Help
)

$ErrorActionPreference = 'Stop'
$Script:SelfSource = if ($MyInvocation.MyCommand.ScriptBlock) { $MyInvocation.MyCommand.ScriptBlock.ToString() } else { "" }
try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12 -bor [Net.SecurityProtocolType]::Tls13
} catch {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
}

$DefaultRepo = if ($env:NANO_REPO) { $env:NANO_REPO } else { "bi-box/nano-os" }
$DefaultVersion = if ($env:NANO_VERSION) { $env:NANO_VERSION } else { "latest" }
$DefaultDir = if ($env:NANO_DIR) { $env:NANO_DIR } else { Join-Path $env:LOCALAPPDATA "NanoOS" }

# Detect if running from an installed nos.ps1 copy.
$ScriptDir = ""
if ($PSCommandPath) {
    $ScriptDir = Split-Path -Parent $PSCommandPath
}
if (-not $Dir) {
    if ($ScriptDir -and (Test-Path (Join-Path $ScriptDir "nano.exe")) -and (Test-Path (Join-Path $ScriptDir "nano.env"))) {
        $Dir = $ScriptDir
    } else {
        $Dir = $DefaultDir
    }
}
$EnvFile = Join-Path $Dir "nano.env"
$ExePath = Join-Path $Dir "nano.exe"

function Write-Info([string]$m) { Write-Host "[nano] $m" -ForegroundColor Cyan }
function Write-Ok([string]$m)   { Write-Host "[ ok ] $m" -ForegroundColor Green }
function Write-Warn([string]$m) { Write-Host "[warn] $m" -ForegroundColor Yellow }
function Write-Err([string]$m)  { Write-Host "[err ] $m" -ForegroundColor Red }

function Show-Usage {
    @"
NanoOS Windows 一键安装与快捷控制台 (Windows 10 / 11 / Server)

装完后的快捷指令（随时在 PowerShell 或 CMD 敲 nos）:
  nos                 打开交互式控制台菜单
  nos up / start      后台无窗口启动面板并显示访问地址
  nos stop            停止面板进程
  nos restart         重启面板
  nos open            用默认浏览器打开面板
  nos info / status   查看版本、运行状态、端口、访问地址与密码
  nos port [端口]     修改监听端口并自动重启（默认 8745）
  nos passwd [密码]   重置管理员密码并重启
  nos log             查看最近 40 行运行日志
  nos update          检测 GitHub 最新版本并无损升级
  nos uninstall       卸载面板（加 -Purge 一并删除数据目录）

安装参数:
  -Port <端口>        指定监听端口（默认 8745）
  -Listen <地址>      完整监听地址（如 :8745 或 127.0.0.1:8745）
  -Dir <目录>         安装目录（默认 %LOCALAPPDATA%\NanoOS，无需管理员权限）
  -Data <目录>        数据目录（默认 <Dir>\data）
  -Password <密码>    预设管理员密码（首次安装留空自动生成 16 位强密码）
  -Version <版本>     指定版本标签（默认 latest）
  -Repo <owner/repo>  GitHub 仓库（默认 bi-box/nano-os）
  -Mirror <前缀>      下载加速镜像前缀（如 https://gh-proxy.com/）
  -FromZip <路径>     从本地 nano-windows-*.zip 离线安装
  -FromDir <目录>     从本地目录（含 nano.exe）离线安装
  -NoStart            仅安装不立即启动
  -NoAutostart        不注册开机自启任务
  -Yes                非交互模式
"@ | Write-Host
}

function Read-EnvMap([string]$path) {
    $map = [ordered]@{}
    if (-not (Test-Path $path)) { return $map }
    foreach ($line in (Get-Content -Path $path -Encoding UTF8)) {
        $t = $line.Trim()
        if (-not $t -or $t.StartsWith("#")) { continue }
        $idx = $t.IndexOf("=")
        if ($idx -gt 0) {
            $k = $t.Substring(0, $idx).Trim()
            $v = $t.Substring($idx + 1).Trim().Trim('"', "'")
            $map[$k] = $v
        }
    }
    return $map
}

function Save-EnvMap([string]$path, $map) {
    $lines = @("# NanoOS Windows configuration (auto-managed by nos)")
    foreach ($k in $map.Keys) {
        $lines += "$k=$($map[$k])"
    }
    $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
    [System.IO.File]::WriteAllLines($path, $lines, $utf8NoBom)
    try {
        $user = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
        & icacls $path /inheritance:r /grant:r "${user}:(R,W)" 2>&1 | Out-Null
    } catch {}
}

function New-RandomPassword([int]$len = 16) {
    $chars = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
    $rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()
    $bytes = New-Object byte[] $len
    $rng.GetBytes($bytes)
    $sb = New-Object System.Text.StringBuilder
    foreach ($b in $bytes) {
        [void]$sb.Append($chars[$b % $chars.Length])
    }
    return $sb.ToString()
}

function Get-NanoArch {
    $arch = $env:PROCESSOR_ARCHITECTURE
    if ($env:PROCESSOR_ARCHITEW6432) { $arch = $env:PROCESSOR_ARCHITEW6432 }
    switch ($arch.ToUpperInvariant()) {
        "ARM64" { return "arm64" }
        "AMD64" { return "amd64" }
        default { throw "暂不支持当前 CPU 架构: $arch（仅支持 amd64 / arm64）" }
    }
}

function Get-ListenPort([string]$listenStr) {
    if (-not $listenStr) { return 8745 }
    $idx = $listenStr.LastIndexOf(":")
    if ($idx -ge 0) {
        $p = $listenStr.Substring($idx + 1)
        $n = 0
        if ([int]::TryParse($p, [ref]$n) -and $n -gt 0 -and $n -le 65535) { return $n }
    }
    return 8745
}

function Get-LanIP {
    try {
        $ips = [System.Net.Dns]::GetHostAddresses([System.Net.Dns]::GetHostName()) |
            Where-Object { $_.AddressFamily -eq [System.Net.Sockets.AddressFamily]::InterNetwork -and -not [System.Net.IPAddress]::IsLoopback($_) } |
            ForEach-Object { $_.IPAddressToString } |
            Where-Object { $_ -notlike "169.254.*" }
        if ($ips) { return ($ips | Select-Object -First 1) }
    } catch {}
    return ""
}

function Resolve-MirrorUrl([string]$url, [string]$mirrorPrefix) {
    if (-not $mirrorPrefix) { return $url }
    $p = $mirrorPrefix.TrimEnd("/")
    return "$p/$url"
}

function Get-LatestTag([string]$repoName) {
    $api = "https://api.github.com/repos/$repoName/releases/latest"
    $hdr = @{ "User-Agent" = "NanoOS-Windows-Installer/1.0"; "Accept" = "application/vnd.github+json" }
    $res = Invoke-RestMethod -Uri $api -Headers $hdr -TimeoutSec 20
    if (-not $res.tag_name) { throw "无法获取 GitHub 最新版本号" }
    return [string]$res.tag_name
}

function Get-InstalledProcess {
    $normExe = ""
    if (Test-Path $ExePath) {
        $normExe = (Resolve-Path $ExePath).Path.ToLowerInvariant()
    }
    $procs = @()
    foreach ($p in @(Get-Process -Name "nano" -ErrorAction SilentlyContinue)) {
        $pPath = ""
        try { $pPath = $p.Path } catch {}
        if (-not $pPath) {
            try { $pPath = $p.MainModule.FileName } catch {}
        }
        if (-not $normExe -or ($pPath -and $pPath.ToLowerInvariant() -eq $normExe)) {
            $procs += $p
        }
    }
    if ($procs.Count -eq 0) {
        try {
            $wmi = @(Get-CimInstance Win32_Process -Filter "Name='nano.exe'" -ErrorAction SilentlyContinue)
            foreach ($p in $wmi) {
                if (-not $normExe -or ($p.ExecutablePath -and $p.ExecutablePath.ToLowerInvariant() -eq $normExe)) {
                    $procs += $p
                }
            }
        } catch {}
    }
    return $procs
}

function Stop-Nano {
    $procs = @(Get-InstalledProcess | Where-Object { $_ -ne $null })
    if ($procs.Count -eq 0) {
        Write-Info "NanoOS 当前未运行"
        return
    }
    foreach ($p in $procs) {
        $procId = if ($p.ProcessId) { $p.ProcessId } else { $p.Id }
        try {
            Stop-Process -Id $procId -Force -ErrorAction SilentlyContinue
        } catch {}
    }
    Start-Sleep -Milliseconds 600
    Write-Ok "已停止 NanoOS 进程"
}

function Start-Nano {
    if (-not (Test-Path $ExePath)) {
        throw "未找到 $ExePath，请先执行安装"
    }
    $cfg = Read-EnvMap $EnvFile
    $listenVal = if ($cfg["NANO_LISTEN"]) { $cfg["NANO_LISTEN"] } else { ":8745" }
    $dataVal = if ($cfg["NANO_DATA_DIR"]) { $cfg["NANO_DATA_DIR"] } else { Join-Path $Dir "data" }
    $pwVal = if ($cfg["NANO_ADMIN_PASSWORD"]) { $cfg["NANO_ADMIN_PASSWORD"] } else { "" }
    $portNum = Get-ListenPort $listenVal

    $existing = @(Get-InstalledProcess | Where-Object { $_ -ne $null })
    if ($existing.Count -gt 0) {
        Write-Ok "NanoOS 已在运行中 -> http://127.0.0.1:$portNum"
        return
    }

    if (-not (Test-Path $dataVal)) { New-Item -ItemType Directory -Path $dataVal -Force | Out-Null }
    $logOut = Join-Path $dataVal "nano.out.log"
    $logErr = Join-Path $dataVal "nano.log"

    # Keep log file bounded on restart.
    foreach ($lf in @($logOut, $logErr)) {
        if ((Test-Path $lf) -and (Get-Item $lf).Length -gt 2MB) {
            Move-Item -Path $lf -Destination ($lf + ".old") -Force -ErrorAction SilentlyContinue
        }
    }

    # Use Start-Process with redirected logs & Hidden window so it detaches cleanly on PS 5.1 & 7+.
    $oldEnv = @{}
    foreach ($k in $cfg.Keys) {
        $oldEnv[$k] = [Environment]::GetEnvironmentVariable($k, "Process")
        [Environment]::SetEnvironmentVariable($k, $cfg[$k], "Process")
    }
    [Environment]::SetEnvironmentVariable("NANO_LISTEN", $listenVal, "Process")
    [Environment]::SetEnvironmentVariable("NANO_DATA_DIR", $dataVal, "Process")
    try {
        $proc = Start-Process -FilePath $ExePath `
            -ArgumentList @("serve", "--addr", $listenVal, "--data", $dataVal, "--mode", "full") `
            -WorkingDirectory $Dir `
            -WindowStyle Hidden `
            -RedirectStandardOutput $logOut `
            -RedirectStandardError $logErr `
            -PassThru
    } finally {
        foreach ($k in $oldEnv.Keys) {
            [Environment]::SetEnvironmentVariable($k, $oldEnv[$k], "Process")
        }
    }

    $healthy = $false
    $verStr = ""
    for ($i = 0; $i -lt 20; $i++) {
        Start-Sleep -Milliseconds 300
        try {
            $h = Invoke-RestMethod -Uri "http://127.0.0.1:$portNum/api/health" -TimeoutSec 2
            if ($h.ok) {
                $healthy = $true
                $verStr = $h.version
                break
            }
        } catch {}
    }

    if ($healthy) {
        Write-Ok "NanoOS v$verStr 已启动 (PID=$($proc.Id))"
        Write-Host "  本机地址 : http://127.0.0.1:$portNum" -ForegroundColor Green
        $lan = Get-LanIP
        if ($lan -and ($listenVal.StartsWith(":") -or $listenVal.StartsWith("0.0.0.0:"))) {
            Write-Host "  局域网   : http://${lan}:$portNum" -ForegroundColor Green
        }
        if ($pwVal) {
            Write-Host "  管理密码 : $pwVal" -ForegroundColor Yellow
        }
    } else {
        Write-Warn "进程已拉起 (PID=$($proc.Id))，但健康检查暂未响应；最近日志："
        if (Test-Path $logErr) { Get-Content -Path $logErr -Tail 15 -Encoding UTF8 | Write-Host }
    }
}

function Register-Autostart {
    $nosCmd = Join-Path $Dir "nos.cmd"
    $taskName = "NanoOS"
    try {
        $actionObj = New-ScheduledTaskAction -Execute "powershell.exe" -Argument "-NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -File `"$(Join-Path $Dir 'nos.ps1')`" up"
        $triggerObj = New-ScheduledTaskTrigger -AtLogOn
        $settingsObj = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit (New-TimeSpan -Minutes 5)
        Register-ScheduledTask -TaskName $taskName -Action $actionObj -Trigger $triggerObj -Settings $settingsObj -Force -ErrorAction Stop | Out-Null
        Write-Ok "已注册当前用户登录自启任务 (Scheduled Task: $taskName)"
        return
    } catch {
        # Fallback to HKCU Run registry key (never needs Administrator rights).
        try {
            $runKey = "HKCU:\Software\Microsoft\Windows\CurrentVersion\Run"
            $val = "powershell.exe -NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -File `"$(Join-Path $Dir 'nos.ps1')`" up"
            Set-ItemProperty -Path $runKey -Name "NanoOS" -Value $val -Force
            Write-Ok "已写入用户登录自启项 (HKCU\...\Run\NanoOS)"
        } catch {
            Write-Warn "自动注册开机自启失败（可随时运行 nos up 手动启动）: $_"
        }
    }
    $null = $nosCmd
}

function Unregister-Autostart {
    try {
        Unregister-ScheduledTask -TaskName "NanoOS" -Confirm:$false -ErrorAction SilentlyContinue
    } catch {}
    try {
        Remove-ItemProperty -Path "HKCU:\Software\Microsoft\Windows\CurrentVersion\Run" -Name "NanoOS" -ErrorAction SilentlyContinue
    } catch {}
}

function Add-ToUserPath([string]$targetDir) {
    $cur = [Environment]::GetEnvironmentVariable("Path", "User")
    $parts = @()
    if ($cur) { $parts = $cur.Split(";") | Where-Object { $_ -and $_.Trim() -ne "" } }
    $exists = $false
    foreach ($p in $parts) {
        if ($p.TrimEnd("\").Equals($targetDir.TrimEnd("\"), [System.StringComparison]::OrdinalIgnoreCase)) {
            $exists = $true
            break
        }
    }
    if (-not $exists) {
        $newPath = ($parts + $targetDir) -join ";"
        [Environment]::SetEnvironmentVariable("Path", $newPath, "User")
        if ($env:Path -notlike "*$targetDir*") {
            $env:Path = "$env:Path;$targetDir"
        }
        Write-Ok "已将 $targetDir 加入用户 PATH（重开终端即可直接输入 nos）"
    }
}

function Remove-FromUserPath([string]$targetDir) {
    $cur = [Environment]::GetEnvironmentVariable("Path", "User")
    if (-not $cur) { return }
    $kept = $cur.Split(";") | Where-Object {
        $_ -and $_.Trim() -ne "" -and -not $_.TrimEnd("\").Equals($targetDir.TrimEnd("\"), [System.StringComparison]::OrdinalIgnoreCase)
    }
    [Environment]::SetEnvironmentVariable("Path", ($kept -join ";"), "User")
}

function Install-NosWrappers([string]$srcScriptPath) {
    $dstPs1 = Join-Path $Dir "nos.ps1"
    if ($srcScriptPath -and (Test-Path $srcScriptPath)) {
        $srcFull = (Resolve-Path $srcScriptPath).Path
        $dstFull = if (Test-Path $dstPs1) { (Resolve-Path $dstPs1).Path } else { $dstPs1 }
        if (-not $srcFull.Equals($dstFull, [System.StringComparison]::OrdinalIgnoreCase)) {
            Copy-Item -Path $srcFull -Destination $dstPs1 -Force
        }
    } elseif ($Script:SelfSource) {
        $utf8Bom = New-Object System.Text.UTF8Encoding($true)
        [System.IO.File]::WriteAllText($dstPs1, $Script:SelfSource, $utf8Bom)
    }
    $cmdPath = Join-Path $Dir "nos.cmd"
    $cmdBody = "@echo off`r`npowershell.exe -NoProfile -ExecutionPolicy Bypass -File `"%~dp0nos.ps1`" %* & exit /b %ERRORLEVEL%`r`n"
    [System.IO.File]::WriteAllText($cmdPath, $cmdBody, [System.Text.Encoding]::ASCII)

    $batPath = Join-Path $Dir "启动面板.bat"
    if (-not (Test-Path $batPath)) {
        $batBody = "@echo off`r`npowershell.exe -NoProfile -ExecutionPolicy Bypass -File `"%~dp0nos.ps1`" up`r`npowershell.exe -NoProfile -ExecutionPolicy Bypass -File `"%~dp0nos.ps1`" open`r`npause`r`n"
        [System.IO.File]::WriteAllText($batPath, $batBody, [System.Text.Encoding]::ASCII)
    }
}

function Verify-Sha256([string]$filePath, [string]$expectedHash) {
    if (-not $expectedHash) { return }
    $actual = (Get-FileHash -Path $filePath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($actual -ne $expectedHash.ToLowerInvariant()) {
        throw "SHA-256 校验失败 ($filePath): 期望 $expectedHash，实际 $actual"
    }
    Write-Ok "SHA-256 校验通过: $($actual.Substring(0,16))..."
}

function Install-BinaryFromSource([string]$repoName, [string]$tag, [string]$mirrorPrefix, [string]$zipOverride, [string]$dirOverride) {
    $stage = Join-Path $Dir ".stage"
    if (Test-Path $stage) { Remove-Item -Path $stage -Recurse -Force -ErrorAction SilentlyContinue }
    New-Item -ItemType Directory -Path $stage -Force | Out-Null

    try {
        $srcExe = ""
        $srcPs1 = $PSCommandPath

        if ($dirOverride) {
            $cand = Join-Path $dirOverride "nano.exe"
            if (-not (Test-Path $cand)) { throw "目录 $dirOverride 下未找到 nano.exe" }
            $srcExe = $cand
            if (Test-Path (Join-Path $dirOverride "install.ps1")) { $srcPs1 = Join-Path $dirOverride "install.ps1" }
            Write-Info "从本地目录离线安装: $dirOverride"
        } else {
            $zipFile = $zipOverride
            if (-not $zipFile) {
                $arch = Get-NanoArch
                if (-not $tag -or $tag -eq "latest") {
                    Write-Info "正在查询 $repoName 最新版本..."
                    $tag = Get-LatestTag $repoName
                }
                Write-Info "目标版本: $tag (windows/$arch)"
                $zipName = "nano-windows-$arch.zip"
                $baseUrl = "https://github.com/$repoName/releases/download/$tag"
                $zipUrl = Resolve-MirrorUrl "$baseUrl/$zipName" $mirrorPrefix
                $sumUrl = Resolve-MirrorUrl "$baseUrl/SHA256SUMS" $mirrorPrefix

                $zipFile = Join-Path $stage $zipName
                $sumFile = Join-Path $stage "SHA256SUMS"
                Write-Info "正在下载 $zipUrl ..."
                Invoke-WebRequest -Uri $zipUrl -OutFile $zipFile -UseBasicParsing -TimeoutSec 120
                try {
                    Invoke-WebRequest -Uri $sumUrl -OutFile $sumFile -UseBasicParsing -TimeoutSec 20
                    $want = ""
                    foreach ($ln in (Get-Content -Path $sumFile -Encoding UTF8)) {
                        if ($ln -match "^\s*([0-9a-fA-F]{64})\s+\*?$([regex]::Escape($zipName))\s*$") {
                            $want = $Matches[1]
                            break
                        }
                    }
                    if ($want) { Verify-Sha256 $zipFile $want }
                } catch {
                    Write-Warn "未获取到外部 SHA256SUMS，继续校验包内清单"
                }
            } else {
                Write-Info "从本地压缩包离线安装: $zipFile"
            }

            $extractDir = Join-Path $stage "unpacked"
            Expand-Archive -Path $zipFile -DestinationPath $extractDir -Force
            $srcExe = Join-Path $extractDir "nano.exe"
            if (-not (Test-Path $srcExe)) { throw "压缩包内缺少 nano.exe" }
            $innerSum = Join-Path $extractDir "SHA256SUMS"
            if (Test-Path $innerSum) {
                foreach ($ln in (Get-Content -Path $innerSum -Encoding UTF8)) {
                    if ($ln -match "^\s*([0-9a-fA-F]{64})\s+\*?nano\.exe\s*$") {
                        Verify-Sha256 $srcExe $Matches[1]
                        break
                    }
                }
            }
            if (Test-Path (Join-Path $extractDir "install.ps1")) { $srcPs1 = Join-Path $extractDir "install.ps1" }
        }

        Stop-Nano
        Copy-Item -Path $srcExe -Destination $ExePath -Force
        Install-NosWrappers $srcPs1
        return $tag
    } finally {
        Remove-Item -Path $stage -Recurse -Force -ErrorAction SilentlyContinue
    }
}

function Show-Info {
    $cfg = Read-EnvMap $EnvFile
    $listenVal = if ($cfg["NANO_LISTEN"]) { $cfg["NANO_LISTEN"] } else { ":8745" }
    $dataVal = if ($cfg["NANO_DATA_DIR"]) { $cfg["NANO_DATA_DIR"] } else { Join-Path $Dir "data" }
    $portNum = Get-ListenPort $listenVal
    $procs = @(Get-InstalledProcess | Where-Object { $_ -ne $null })
    $running = ($procs.Count -gt 0)
    $ver = ""
    if (Test-Path $ExePath) {
        try { $ver = (& $ExePath version 2>&1) -join "" } catch {}
    }

    Write-Host ""
    Write-Host "================ NanoOS (Windows) ================" -ForegroundColor Cyan
    Write-Host ("  状态     : " + $(if ($running) { "运行中 (PID=" + $(if ($procs[0].ProcessId) { $procs[0].ProcessId } else { $procs[0].Id }) + ")" } else { "已停止" })) -ForegroundColor $(if ($running) { "Green" } else { "Yellow" })
    Write-Host "  版本     : $ver"
    Write-Host "  安装目录 : $Dir"
    Write-Host "  数据目录 : $dataVal"
    Write-Host "  本机地址 : http://127.0.0.1:$portNum"
    $lan = Get-LanIP
    if ($lan) { Write-Host "  局域网   : http://${lan}:$portNum" }
    if ($cfg["NANO_ADMIN_PASSWORD"]) {
        Write-Host "  管理密码 : $($cfg['NANO_ADMIN_PASSWORD'])" -ForegroundColor Yellow
    }
    Write-Host "==================================================" -ForegroundColor Cyan
}

function Invoke-Install {
    if (-not (Test-Path $Dir)) { New-Item -ItemType Directory -Path $Dir -Force | Out-Null }
    $cfg = Read-EnvMap $EnvFile

    $repoUse = if ($Repo) { $Repo } elseif ($cfg["NANO_REPO"]) { $cfg["NANO_REPO"] } else { $DefaultRepo }
    $verUse = if ($Version) { $Version } else { $DefaultVersion }
    $mirrorUse = if ($Mirror) { $Mirror } elseif ($cfg["NANO_MIRROR"]) { $cfg["NANO_MIRROR"] } else { "" }

    $listenUse = if ($Listen) { $Listen } elseif ($Port -gt 0) { ":$Port" } elseif ($cfg["NANO_LISTEN"]) { $cfg["NANO_LISTEN"] } else { ":8745" }
    $dataUse = if ($Data) { $Data } elseif ($cfg["NANO_DATA_DIR"]) { $cfg["NANO_DATA_DIR"] } else { Join-Path $Dir "data" }
    $pwUse = if ($Password) { $Password } elseif ($cfg["NANO_ADMIN_PASSWORD"]) { $cfg["NANO_ADMIN_PASSWORD"] } else { New-RandomPassword 16 }

    if (-not $Yes -and -not $FromZip -and -not $FromDir -and $Port -eq 0 -and -not $Listen) {
        Write-Host ""
        Write-Host "==================================================" -ForegroundColor Cyan
        Write-Host "  NanoOS Windows 一键部署向导" -ForegroundColor Cyan
        Write-Host "==================================================" -ForegroundColor Cyan
        $inPort = Read-Host "监听端口（默认 $(Get-ListenPort $listenUse)，回车使用默认）"
        if ($inPort -and $inPort -match '^\d+$') { $listenUse = ":$inPort" }
    }

    $installedTag = Install-BinaryFromSource $repoUse $verUse $mirrorUse $FromZip $FromDir

    $cfg["NANO_LISTEN"] = $listenUse
    $cfg["NANO_DATA_DIR"] = $dataUse
    $cfg["NANO_ADMIN_PASSWORD"] = $pwUse
    $cfg["NANO_REPO"] = $repoUse
    if ($mirrorUse) { $cfg["NANO_MIRROR"] = $mirrorUse }
    if ($installedTag) { $cfg["NANO_VERSION"] = $installedTag }
    Save-EnvMap $EnvFile $cfg

    Add-ToUserPath $Dir
    if (-not $NoAutostart) {
        Register-Autostart
    }
    if (-not $NoStart) {
        Start-Nano
    } else {
        Write-Ok "安装完成（-NoStart 已跳过启动，随时输入 nos up 启动）"
    }
    Write-Host ""
    Write-Info "随时在任意 CMD / PowerShell 窗口输入 nos 打开控制菜单。"
}

function Invoke-Update {
    if (-not (Test-Path $ExePath)) {
        Invoke-Install
        return
    }
    $cfg = Read-EnvMap $EnvFile
    $repoUse = if ($Repo) { $Repo } elseif ($cfg["NANO_REPO"]) { $cfg["NANO_REPO"] } else { $DefaultRepo }
    $mirrorUse = if ($Mirror) { $Mirror } elseif ($cfg["NANO_MIRROR"]) { $cfg["NANO_MIRROR"] } else { "" }

    $curVer = ""
    try {
        $vOut = (& $ExePath version 2>&1) -join ""
        if ($vOut -match '(\d+\.\d+\.\d+)') { $curVer = "v" + $Matches[1] }
    } catch {}

    $targetTag = if ($Version) { $Version } else { Get-LatestTag $repoUse }
    Write-Info "当前版本: $curVer  |  最新版本: $targetTag"
    if ($curVer -and $curVer -eq $targetTag -and -not $FromZip -and -not $FromDir) {
        Write-Ok "已是最新版本，无需更新"
        return
    }
    $null = Install-BinaryFromSource $repoUse $targetTag $mirrorUse $FromZip $FromDir
    $cfg["NANO_VERSION"] = $targetTag
    Save-EnvMap $EnvFile $cfg
    Start-Nano
    Write-Ok "已无损升级至 $targetTag"
}

function Invoke-Uninstall {
    Stop-Nano
    Unregister-Autostart
    Remove-FromUserPath $Dir
    if ($Purge) {
        if (Test-Path $Dir) { Remove-Item -Path $Dir -Recurse -Force -ErrorAction SilentlyContinue }
        Write-Ok "已彻底卸载 NanoOS 并清除全部数据 ($Dir)"
    } else {
        foreach ($f in @("nano.exe", "nos.ps1", "nos.cmd", "启动面板.bat")) {
            $p = Join-Path $Dir $f
            if (Test-Path $p) { Remove-Item -Path $p -Force -ErrorAction SilentlyContinue }
        }
        Write-Ok "已卸载 NanoOS 程序与自启项，数据已保留在 $Dir\data（如需彻底清除请加 -Purge）"
    }
}

function Show-Menu {
    while ($true) {
        Show-Info
        Write-Host "  1. 启动面板 (up)          6. 修改端口 (port)"
        Write-Host "  2. 停止面板 (stop)        7. 重置密码 (passwd)"
        Write-Host "  3. 重启面板 (restart)     8. 查看日志 (log)"
        Write-Host "  4. 浏览器打开 (open)      9. 检测更新 (update)"
        Write-Host "  5. 刷新信息 (info)       10. 卸载面板 (uninstall)"
        Write-Host "  0. 退出"
        Write-Host ""
        $choice = Read-Host "请输入序号"
        switch ($choice.Trim()) {
            "1" { Start-Nano }
            "2" { Stop-Nano }
            "3" { Stop-Nano; Start-Nano }
            "4" {
                $cfg = Read-EnvMap $EnvFile
                $p = Get-ListenPort $cfg["NANO_LISTEN"]
                Start-Process "http://127.0.0.1:$p"
            }
            "5" { }
            "6" {
                $np = Read-Host "请输入新端口号 (1-65535)"
                if ($np -match '^\d+$' -and [int]$np -ge 1 -and [int]$np -le 65535) {
                    $cfg = Read-EnvMap $EnvFile
                    $cfg["NANO_LISTEN"] = ":$np"
                    Save-EnvMap $EnvFile $cfg
                    Stop-Nano; Start-Nano
                } else { Write-Warn "无效端口" }
            }
            "7" {
                $npw = Read-Host "请输入新密码（留空自动随机生成）"
                if (-not $npw) { $npw = New-RandomPassword 16 }
                $cfg = Read-EnvMap $EnvFile
                $cfg["NANO_ADMIN_PASSWORD"] = $npw
                Save-EnvMap $EnvFile $cfg
                Write-Ok "新密码已设置: $npw"
                Stop-Nano; Start-Nano
            }
            "8" {
                $cfg = Read-EnvMap $EnvFile
                $d = if ($cfg["NANO_DATA_DIR"]) { $cfg["NANO_DATA_DIR"] } else { Join-Path $Dir "data" }
                $lf = Join-Path $d "nano.log"
                if (Test-Path $lf) { Get-Content -Path $lf -Tail 40 -Encoding UTF8 | Write-Host } else { Write-Info "暂无日志" }
            }
            "9" { Invoke-Update }
            "10" {
                $ans = Read-Host "确认卸载 NanoOS？输入 y 仅删程序，输入 purge 连同数据彻底清除"
                if ($ans -eq "purge") { $script:Purge = $true; Invoke-Uninstall; return }
                elseif ($ans -eq "y" -or $ans -eq "Y") { Invoke-Uninstall; return }
            }
            "0" { return }
            default { Write-Warn "无效选项" }
        }
    }
}

# ---- Main Dispatch ----
if ($Help -or $Action -in @("help", "/help", "-h", "--help")) {
    Show-Usage
    exit 0
}

$act = $Action.ToLowerInvariant()
if (-not $act) {
    if (Test-Path $ExePath) {
        if ($FromZip -or $FromDir -or $Port -gt 0 -or $Listen -or $Password -or $Yes) {
            Invoke-Install
        } else {
            Show-Menu
        }
    } else {
        Invoke-Install
    }
    exit 0
}

switch ($act) {
    "install"   { Invoke-Install }
    "up"        { Start-Nano }
    "start"     { Start-Nano }
    "stop"      { Stop-Nano }
    "down"      { Stop-Nano }
    "restart"   { Stop-Nano; Start-Nano }
    "open"      {
        $cfg = Read-EnvMap $EnvFile
        $p = Get-ListenPort $cfg["NANO_LISTEN"]
        Start-Process "http://127.0.0.1:$p"
    }
    "info"      { Show-Info }
    "status"    { Show-Info }
    "port"      {
        $np = if ($Arg1) { $Arg1 } elseif ($Port -gt 0) { "$Port" } else { Read-Host "请输入新端口号" }
        if ($np -match '^\d+$' -and [int]$np -ge 1 -and [int]$np -le 65535) {
            $cfg = Read-EnvMap $EnvFile
            $cfg["NANO_LISTEN"] = ":$np"
            Save-EnvMap $EnvFile $cfg
            Stop-Nano; Start-Nano
        } else { throw "无效端口号: $np" }
    }
    "passwd"    {
        $npw = if ($Arg1) { $Arg1 } elseif ($Password) { $Password } else { New-RandomPassword 16 }
        $cfg = Read-EnvMap $EnvFile
        $cfg["NANO_ADMIN_PASSWORD"] = $npw
        Save-EnvMap $EnvFile $cfg
        Write-Ok "管理员密码已重置为: $npw"
        Stop-Nano; Start-Nano
    }
    "password"  {
        $npw = if ($Arg1) { $Arg1 } elseif ($Password) { $Password } else { New-RandomPassword 16 }
        $cfg = Read-EnvMap $EnvFile
        $cfg["NANO_ADMIN_PASSWORD"] = $npw
        Save-EnvMap $EnvFile $cfg
        Write-Ok "管理员密码已重置为: $npw"
        Stop-Nano; Start-Nano
    }
    "log"       {
        $cfg = Read-EnvMap $EnvFile
        $d = if ($cfg["NANO_DATA_DIR"]) { $cfg["NANO_DATA_DIR"] } else { Join-Path $Dir "data" }
        $lf = Join-Path $d "nano.log"
        if (Test-Path $lf) { Get-Content -Path $lf -Tail 40 -Encoding UTF8 | Write-Host } else { Write-Info "暂无日志" }
    }
    "logs"      {
        $cfg = Read-EnvMap $EnvFile
        $d = if ($cfg["NANO_DATA_DIR"]) { $cfg["NANO_DATA_DIR"] } else { Join-Path $Dir "data" }
        $lf = Join-Path $d "nano.log"
        if (Test-Path $lf) { Get-Content -Path $lf -Tail 40 -Encoding UTF8 | Write-Host } else { Write-Info "暂无日志" }
    }
    "update"    { Invoke-Update }
    "upgrade"   { Invoke-Update }
    "uninstall" { Invoke-Uninstall }
    default     { Write-Err "未知指令: $Action"; Show-Usage; exit 1 }
}
