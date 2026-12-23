@echo off
setlocal
cd /d "%~dp0..\..\..\..\.local\rdp061query" || exit /b 1
call "%ProgramFiles(x86)%\Microsoft Visual Studio\18\BuildTools\VC\Auxiliary\Build\vcvars64.bat" || exit /b 1
cmake --fresh -S MCPHttpTransport -B native -G Ninja -DCMAKE_BUILD_TYPE=Release || exit /b 1
cmake --build native --target MCPHttpTransport || exit /b 1
copy /y native\MCPHttpTransport.dll epf\MCPToolkit\Templates\MCPHttpTransport\Ext\Template.bin
