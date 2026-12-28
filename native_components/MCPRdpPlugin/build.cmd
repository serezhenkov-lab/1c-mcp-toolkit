@echo off
setlocal
if "%~1"=="" exit /b 2
set "src=%~dp0"
set "variant="
if /I "%~2"=="dev" set "variant=/DTOOLKIT_DEV"
if /I "%~3"=="dev" set "variant=/DTOOLKIT_DEV"
cd /d "%~f1" || exit /b 1
if not defined VSCMD_VER call "%ProgramFiles(x86)%\Microsoft Visual Studio\18\BuildTools\VC\Auxiliary\Build\vcvars64.bat"
if errorlevel 1 exit /b 1
if /I "%~2"=="native" (
    if exist toolkit-proxy.exe exit /b 2
    cl /nologo /std:c++17 /EHsc /O2 /MT /W4 /WX %variant% "%src%tests\lifecycle.cpp" /Fe:toolkit-proxy.exe ole32.lib || exit /b 1
)
if not exist toolkit-proxy.exe exit /b 2
powershell.exe -NoProfile -Command "$ErrorActionPreference='Stop'; $hash=[BitConverter]::ToString([Security.Cryptography.SHA256]::Create().ComputeHash([IO.File]::ReadAllBytes('toolkit-proxy.exe'))).Replace('-',''); if ($hash.Length -ne 64) {exit 1}; [IO.File]::WriteAllText('proxy_hash.h', ('constexpr char proxyHash[]='+[char]34+$hash+[char]34+';'))" || exit /b 1
set "testPipe="
if /I "%~2"=="test" set "testPipe=/DTOOLKIT_ISOLATED_TEST_PIPE"
if /I "%~2"=="native" set "testPipe=/DTOOLKIT_NATIVE_TEST_PIPE"
cl /nologo /std:c++17 /EHsc /O2 /MT /W4 /WX /guard:cf %variant% %testPipe% /I. /LD "%src%plugin.cpp" /Fe:MCPRdpPlugin.dll ole32.lib advapi32.lib bcrypt.lib /link /guard:cf /DYNAMICBASE /NXCOMPAT || exit /b 1
if /I "%~2"=="test" cl /nologo /std:c++17 /EHsc /O2 /MT /W4 /WX %variant% "%src%tests\host.cpp" /Fe:dvc-host.exe ole32.lib
exit /b %errorlevel%
