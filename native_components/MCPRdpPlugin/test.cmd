@echo off
setlocal
set "out=%TEMP%\MCPRdpPlugin-%RANDOM%-%RANDOM%"
if not "%~1"=="" set "out=%~f1"
if exist "%out%" exit /b 2
mkdir "%out%\native" || exit /b 1
echo Test output: "%out%"
set "tags="
set "variant="
if /I "%~3"=="dev" (
    set "tags=-tags=toolkit_dev"
    set "variant=dev"
)
call "%~dp0build.cmd" "%out%\native" native %variant% || exit /b 1
cd /d "%out%\native" || exit /b 1
.\toolkit-proxy.exe || exit /b 1
if /I "%~2"=="native" exit /b 0
cd /d "%~dp0..\..\go-proxy" || exit /b 1
go test %tags% -c -o "%out%\toolkit-proxy.exe" . || exit /b 1
call "%~dp0build.cmd" "%out%" test %variant% || exit /b 1
set "TOOLKIT_DVC_TEST=1"
"%out%\toolkit-proxy.exe" -test.v -test.run "^TestDVCPlugin$" -test.timeout 45s
exit /b %errorlevel%
