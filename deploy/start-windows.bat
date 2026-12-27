@echo off
chcp 65001 >nul
setlocal
cd /d "%~dp0"
if "%NANO_LISTEN%"=="" set "NANO_LISTEN=:8745"
if "%NANO_DATA_DIR%"=="" set "NANO_DATA_DIR=%~dp0data"

set "PORT=%NANO_LISTEN%"
for /f "tokens=1,2 delims=:" %%a in ("%NANO_LISTEN%") do (
  if not "%%b"=="" (set "PORT=%%b") else (set "PORT=%%a")
)

echo ==================================================
echo   NanoOS Windows Portable Launcher
echo   Panel URL: http://127.0.0.1:%PORT%
echo   Data Dir : %NANO_DATA_DIR%
echo   (Close this window or press Ctrl+C to stop)
echo ==================================================
echo.

start "" cmd /c "timeout /t 2 /nobreak >nul && start http://127.0.0.1:%PORT%"
"%~dp0nano.exe" serve --addr "%NANO_LISTEN%" --data "%NANO_DATA_DIR%" --mode full
pause
