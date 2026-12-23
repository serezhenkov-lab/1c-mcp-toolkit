@echo off
setlocal
cd /d "%~dp0" || exit /b 1
for /f "usebackq tokens=*" %%i in (`"%ProgramFiles(x86)%\Microsoft Visual Studio\Installer\vswhere.exe" -latest -products * -requires Microsoft.VisualStudio.Component.VC.Tools.x86.x64 -property installationPath`) do set "VSROOT=%%i"
if not defined VSROOT exit /b 1
call "%VSROOT%\VC\Auxiliary\Build\vcvars64.bat" || exit /b 1
set "src=%cd%"
if not exist ..\..\..\.local\rdp061 mkdir ..\..\..\.local\rdp061
cd ..\..\..\.local\rdp061 || exit /b 1
set "opts=/nologo /std:c++17 /EHsc /O2 /MT /W4 /guard:cf"
cl %opts% /LD "%src%\client.cpp" /Fe:Mcp061.dll /link /guard:cf || exit /b 1
cl %opts% "%src%\terminal.cpp" /Fe:bench061.exe /link /guard:cf || exit /b 1
bench061.exe --self-test || exit /b 1
copy /y "%src%\run.ps1" . >nul || exit /b 1
powershell.exe -NoProfile -Command "(Get-FileHash .\bench061.exe).Hash | Set-Content -Encoding ascii bench061.sha256"
