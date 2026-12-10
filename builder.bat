@echo off
chcp 65001 >nul
title POSGo2 Builder
color 0B

echo ===================================================
echo    POSGo2 Builder - Compilacion multiplataforma
echo ===================================================
echo.

cd /d "%~dp0"

set CGO_ENABLED=0
set LDFLAGS=-s -w

set VERSION=
for /f "tokens=*" %%i in ('git describe --tags --always --dirty 2^>nul') do set VERSION=%%i
if "%VERSION%"=="" set VERSION=dev

set BUILD_TIME=%date% %time%

echo   Version : %VERSION%
echo   Fecha   : %BUILD_TIME%
echo.

REM --- Windows AMD64 ---
echo [1/2] Compilando Windows AMD64...
set GOOS=windows
set GOARCH=amd64
if not exist "bin\windows" mkdir "bin\windows"
go build -ldflags="%LDFLAGS%" -trimpath -o "bin\windows\posgo2.exe" .
if %ERRORLEVEL% NEQ 0 (
    echo [ERROR] Fallo la compilacion para Windows.
    pause
    exit /b 1
)
for %%F in ("bin\windows\posgo2.exe") do echo        bin\windows\posgo2.exe  (%%~zF bytes)
echo.

REM --- Linux AMD64 ---
echo [2/2] Compilando Linux AMD64...
set GOOS=linux
set GOARCH=amd64
if not exist "bin\linux" mkdir "bin\linux"
go build -ldflags="%LDFLAGS%" -trimpath -o "bin\linux\posgo2" .
if %ERRORLEVEL% NEQ 0 (
    echo [ERROR] Fallo la compilacion para Linux.
    pause
    exit /b 1
)
for %%F in ("bin\linux\posgo2") do echo        bin\linux\posgo2  (%%~zF bytes)
echo.

echo ===================================================
echo    Compilacion completada
echo    Windows: bin\windows\posgo2.exe
echo    Linux:   bin\linux\posgo2
echo ===================================================
