@echo off
chcp 65001 >nul
title ERP Go POS
color 0A

echo ===================================================
echo    ERP Go POS - Compilar e Iniciar
echo ===================================================
echo.

cd /d "%~dp0"

echo [1/3] Compilando POS...
set CGO_ENABLED=0
go build -o pos.exe .
if %ERRORLEVEL% NEQ 0 (
    echo.
    echo [ERROR] Fallo la compilacion.
    pause
    exit /b 1
)
echo        Compilacion exitosa
echo.

echo [2/3] Iniciando POS...
start "ERP Go POS" cmd /c "pos.exe -config config.json"
echo        POS iniciado en http://localhost:9090
echo.

echo [3/3] Abriendo navegador...
timeout /t 3 /nobreak >nul
start http://localhost:9090
echo        Navegador abierto
echo.

echo ===================================================
echo    POS operativo en http://localhost:9090
echo ===================================================
