@echo off
title Project Conch
cd /d "%~dp0"

if not exist "bin\conch.exe" (
  echo bin\conch.exe is missing. Keep this file in the project-conch folder.
  goto done
)
if not exist ".env" (
  echo Project Conch isn't set up yet. See README.md, or run:  .\bin\conch.exe setup
  goto done
)
"%SystemRoot%\System32\tasklist.exe" /fi "imagename eq conch.exe" /nh 2>nul | "%SystemRoot%\System32\find.exe" /i "conch.exe" >nul
if not errorlevel 1 (
  echo Project Conch is already running in another window.
  goto done
)

echo Keep this window open to get alerts. Press Ctrl+C to stop.
echo.
bin\conch.exe run

:done
echo.
pause
