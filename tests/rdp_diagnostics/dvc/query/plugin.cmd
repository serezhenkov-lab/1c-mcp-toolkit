@echo off
setlocal
set "src=%~dp0.."
cd /d "%~dp0..\..\..\..\.local\rdp061query" || exit /b 1
call "%ProgramFiles(x86)%\Microsoft Visual Studio\18\BuildTools\VC\Auxiliary\Build\vcvars64.bat" || exit /b 1
cl /nologo /std:c++17 /EHsc /O2 /MT /W4 /guard:cf /DMCP_QUERY_STAND /IMCPHttpTransport\src /LD "%src%\client.cpp" /Fe:McpQ61.dll ole32.lib /link /guard:cf
if errorlevel 1 exit /b 1
cl /nologo /std:c++17 /EHsc /O2 /MT /W4 /IMCPHttpTransport\src "%src%\query\close_test.cpp" /Fe:close_test.exe ole32.lib || exit /b 1
python -c "import subprocess; [subprocess.run(['.\\close_test.exe',case],check=True,timeout=10) for case in ('normal','buffered','before')]"
