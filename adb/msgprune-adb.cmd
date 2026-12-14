@echo off
setlocal
if defined PYTHONPATH (
    set "PYTHONPATH=%~dp0src;%PYTHONPATH%"
) else (
    set "PYTHONPATH=%~dp0src"
)
set "PYTHONUTF8=1"
python -m msgprune %*
