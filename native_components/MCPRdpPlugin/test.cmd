@echo off
setlocal
cd /d "%~dp0..\..\go-proxy" || exit /b 1
set "out=%CD%\..\.local\rdp066\test"
if not exist "%out%" mkdir "%out%"
go test -c -o "%out%\toolkit-proxy.exe" . || exit /b 1
call "%~dp0build.cmd" "%out%" test || exit /b 1
set "TOOLKIT_DVC_TEST=1"
"%out%\toolkit-proxy.exe" -test.v -test.run "^TestDVCPlugin$" -test.timeout 45s
exit /b %errorlevel%
