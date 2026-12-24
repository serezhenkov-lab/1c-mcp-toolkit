@echo off
setlocal
cd /d "%~dp0..\..\..\.." || exit /b 1
if not defined VSCMD_VER call "%ProgramFiles(x86)%\Microsoft Visual Studio\18\BuildTools\VC\Auxiliary\Build\vcvars64.bat" || exit /b 1
cmake -S native_components\MCPHttpTransport -B .local\rdp066\x64 -G Ninja -DCMAKE_BUILD_TYPE=Release || exit /b 1
cmake --build .local\rdp066\x64 --clean-first --target MCPHttpTransport || exit /b 1
cl /nologo /std:c++17 /EHsc /utf-8 /O2 /MT /DNOMINMAX /DWIN32_LEAN_AND_MEAN /Inative_components\MCPHttpTransport\src /Inative_components\QueryLineageAnalyzer\include "%~dp0wire_test.cpp" /Fo.local\rdp066\wire_test.obj /Fe.local\rdp066\wire_test.exe bcrypt.lib ole32.lib crypt32.lib shell32.lib wtsapi32.lib || exit /b 1
.local\rdp066\wire_test.exe || exit /b 1
