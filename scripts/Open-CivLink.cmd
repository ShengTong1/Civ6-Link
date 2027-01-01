@echo off
start "" "%~dp0CivLinkLauncher.exe" %*
if errorlevel 1 (
    echo Launch cancelled or failed. Check the extracted files and approve the UAC prompt to run CivLink.
    pause
    exit /b 1
)
