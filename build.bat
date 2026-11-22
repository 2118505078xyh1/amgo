@echo off
chcp 65001 >nul
REM AMgo 一键构建 + 部署（GUI 子系统，无黑窗口，CPU 渲染省内存）
cd /d "%~dp0"
echo Building AMgo...
go build -ldflags "-H=windowsgui" -o amgo.exe .
if errorlevel 1 (
  echo BUILD FAILED
  pause
  exit /b 1
)
echo Deploying to %LOCALAPPDATA%\Programs\AMgo...
if exist "%LOCALAPPDATA%\Programs\AMgo\amgo.exe" taskkill /F /IM amgo.exe >nul 2>&1
mkdir "%LOCALAPPDATA%\Programs\AMgo" 2>nul
copy /Y amgo.exe "%LOCALAPPDATA%\Programs\AMgo\amgo.exe" >nul
copy /Y amgo.ico "%LOCALAPPDATA%\Programs\AMgo\amgo.ico" >nul
echo Done. Launch from the desktop shortcut.
