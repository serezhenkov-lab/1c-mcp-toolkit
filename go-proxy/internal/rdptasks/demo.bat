@echo off
setlocal enableextensions disabledelayedexpansion
for /l %%n in (1,1,%1) do (
    set "step="
    set /p step=
    if not defined step goto stopped
    echo row %%n
)
exit /b 0
:stopped
exit /b 20
