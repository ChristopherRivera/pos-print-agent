# 🖨️ Óptica Print (`pos-print-agent`) — Agente Multiplataforma de Impresión Térmica ESC/POS

[![GitHub](https://img.shields.io/badge/Developer-ChristopherRivera-181717?style=for-the-badge&logo=github)](https://github.com/ChristopherRivera/pos-print-agent)
[![Release](https://img.shields.io/badge/Release-v2.0.0-6366f1?style=for-the-badge)](https://github.com/ChristopherRivera/pos-print-agent/releases/latest)
[![Go](https://img.shields.io/badge/Go-1.21+-00ADD8?style=for-the-badge&logo=go&logoColor=white)](https://golang.org)
[![Platforms](https://img.shields.io/badge/Platforms-Windows%20%7C%20Linux%20%7C%20macOS-0078D6?style=for-the-badge)](#)
[![License: MIT](https://img.shields.io/badge/License-MIT-emerald.svg?style=for-the-badge)](./LICENSE)

Agente local ultraliviano escrito en **Go (Golang)** para **Windows, Linux y macOS**, diseñado para reemplazar conectores heredados en Java (como *FacturacionCOM Print*). Permite **impresión térmica directa, instantánea y silenciosa (sin diálogo `Ctrl+P`)**, timbre electrónico **PDF417 (SII Chile)**, corte automático de papel y apertura de gaveta monedero por pulso RJ11 desde cualquier ERP web (`HTTPS` o `HTTP`) y **Facturación.cl**.

---

## ⚡ Características Principales (`v2.0.0`)

1. **Multiplataforma sin Dependencias (CGO=0)**: Binario único nativo para **Windows x64** (`winspool.drv`), **Linux x64** (`CUPS` + `/dev/usb/lp*`) y **macOS Apple Silicon / Intel** (`CUPS`). No requiere Java, .NET, Python ni Node.js.
2. **Consumo Mínimo**: ~6 MB de memoria RAM en segundo plano.
3. **Instancia Única + Aviso Inteligente**: Evita procesos duplicados (Mutex Win32 en Windows / `flock` en Linux y macOS). Al iniciar automáticamente con el S.O. corre en modo silencioso (`--silent`).
4. **Inicio Automático Nativo por S.O.**:
   - **Windows**: `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
   - **Linux**: `~/.config/autostart/opticaprint.desktop`
   - **macOS**: `~/Library/LaunchAgents/cl.opticaprint.agent.plist`
5. **Compatible con ERPs en HTTPS**: Incluye cabecera `Access-Control-Allow-Private-Network: true` (CORS + PNA para Chrome/Edge modernos).
6. **Reemplazo Nativo de Facturación.cl**: Servidor WebSocket RFC 6455 en `ws://127.0.0.1:8005/` con generación nativa ESC/POS de timbre **PDF417 (TED SII)** idéntico en Windows, Linux y macOS.
7. **Estabilidad en Producción**: Rotación automática de logs (`optica-print.log` a 5 MB), persistencia de impresora predeterminada (`80mm`/`58mm`) y carpeta de datos con fallback seguro por S.O.

---

## 📥 Descarga para Clientes (Windows, Linux y macOS)

Descarga el binario para tu sistema operativo desde **[Releases](https://github.com/ChristopherRivera/pos-print-agent/releases/latest)**:

- **Windows (64-bit):** `OpticaPrint_windows_amd64.exe` → Doble clic y sigue el aviso para abrir `http://127.0.0.1:8989/`.
- **Linux (Ubuntu, Mint, Debian, Fedora, Arch/CachyOS):** `OpticaPrint_linux_amd64`
  ```bash
  chmod +x OpticaPrint_linux_amd64
  ./OpticaPrint_linux_amd64
  ```
- **macOS (M1/M2/M3/M4):** `OpticaPrint_macos_arm64` · **macOS (Intel):** `OpticaPrint_macos_amd64`
  ```bash
  chmod +x OpticaPrint_macos_arm64
  xattr -d com.apple.quarantine OpticaPrint_macos_arm64
  ./OpticaPrint_macos_arm64
  ```

---

## 🚀 Compilación Multiplataforma desde Código Fuente

```powershell
# Windows x64 (sin consola)
$env:GOOS="windows"; $env:GOARCH="amd64"; $env:CGO_ENABLED="0"
go build -ldflags "-s -w -H=windowsgui" -o OpticaPrint_windows_amd64.exe .

# Linux x64
$env:GOOS="linux"; $env:GOARCH="amd64"; $env:CGO_ENABLED="0"
go build -ldflags "-s -w" -o OpticaPrint_linux_amd64 .

# macOS Apple Silicon (M1-M4) y macOS Intel
$env:GOOS="darwin"; $env:GOARCH="arm64"; $env:CGO_ENABLED="0"
go build -ldflags "-s -w" -o OpticaPrint_macos_arm64 .
$env:GOOS="darwin"; $env:GOARCH="amd64"; $env:CGO_ENABLED="0"
go build -ldflags "-s -w" -o OpticaPrint_macos_amd64 .
```

---

## 📡 Endpoints del Servidor Local (`http://127.0.0.1:8989`)

El servidor incluye soporte completo de **CORS** para que cualquier página del ERP (React / Vite) pueda comunicarse con él.

### 1. `GET /health`
Verifica si el servicio de impresión está activo en la máquina.
```json
{
  "status": "online",
  "app": "OpticaPrint",
  "version": "1.0.0",
  "timestamp": "2026-11-19T11:35:00Z"
}
```

### 2. `GET /printers`
Devuelve la lista de impresoras instaladas en Windows y cuál es la predeterminada.
```json
{
  "success": true,
  "printers": [
    "EPSON TM-T20III",
    "POS-80",
    "Microsoft Print to PDF"
  ],
  "default": "EPSON TM-T20III"
}
```

### 3. `POST /drawer`
Abre la gaveta monedero conectada a la impresora térmica sin imprimir.
```json
// Body (opcional, si no se envía usa la predeterminada)
{
  "printer_name": "EPSON TM-T20III"
}
```

### 4. `POST /print`
Imprime un ticket térmico estructurado con corte de papel y/o gaveta.
```json
{
  "printer_name": "EPSON TM-T20III",
  "paper_width": "80mm",
  "cut_paper": true,
  "open_cash_drawer": true,
  "document_type": "BOLETA",
  "dte_code": 39,
  "folio": "10452",
  "company_name": "Óptica Reflejos",
  "company_rut": "77.123.456-7",
  "company_address": "Arlegui 134, Viña del Mar",
  "branch_name": "Casa Matriz",
  "date": "19-11-2026 11:30",
  "client_name": "Juan Pérez",
  "client_rut": "15.420.312-K",
  "items": [
    {
      "name": "Armazón Ray-Ban Aviator",
      "quantity": 1,
      "unit_price": 45000,
      "total_price": 45000
    },
    {
      "name": "Cristales Antirreflejo BlueLight",
      "quantity": 2,
      "unit_price": 15000,
      "total_price": 30000
    }
  ],
  "net_amount": 63025,
  "iva_amount": 11975,
  "total_amount": 75000,
  "payment_method": "EFECTIVO",
  "paid_amount": 80000,
  "change_amount": 5000,
  "optical_data": {
    "patient_name": "Juan Pérez",
    "doctor_name": "Dra. Macarena Soto",
    "od_esf": "+1.50",
    "od_cil": "-0.50",
    "od_eje": "90°",
    "od_dp": "31.5",
    "oi_esf": "+1.75",
    "oi_cil": "-0.75",
    "oi_eje": "85°",
    "oi_dp": "31.5",
    "addition": "+2.00",
    "lens_type": "Progresivo Digital Orgánico",
    "frame_info": "Ray-Ban Dorado Calibre 55",
    "estimated_date": "22-11-2026",
    "pending_amount": 0
  },
  "footer_notes": "Garantía de 1 año en armazón y tratamientos"
}
```

---

## 🎛️ Centro de Control y Configuración Web (`http://127.0.0.1:8989/`)

ÓpticaPrint cuenta con una interfaz web unificada, accesible desde el navegador o haciendo clic derecho en el ícono de la bandeja de Windows (`🎛️ Centro de Control y Configuración`):

1. **📊 Visión General (Dashboard)**: Monitoreo en vivo de los puertos duales (8989 y 8005), impresora activa, terminal POS y botones de diagnóstico instantáneo.
2. **💳 Terminales POS de Pago**:
   - Selección de Proveedor: **Transbank Integrado**, **Getnet (Santander)** o **Simulador Offline**.
   - Configuración de Puerto Serial RS-232 / USB (`COM1` a `COM8`) y velocidad (`115200`, `9600` baud).
   - Guardado automático en `pos_config.json`.
   - Pruebas en vivo: Heartbeat / Polling (`POST /pos/poll`), simulación de cobro con tarjeta (`POST /pos/sale`) y Cierre de Turno / Lote diario (`POST /pos/close`).
3. **🖨️ Impresoras Térmicas**: Selector de impresora detectada, ancho de papel (80 mm / 58 mm), prueba de impresión térmica y apertura de gaveta.
4. **📋 Monitor de Eventos en Tiempo Real**: Consola oscura con auto-scroll, filtros por origen (`Facturación.cl`, `ERP`, `POS`, `Spooler`, `Sistema`), pausa de streaming, borrado y descarga de logs en archivo `.log`.
5. **📖 Guía de Integración & API**: Ejemplos de código interactivos listos para copiar en JavaScript, Axios y cURL para cada endpoint.
6. **⚙️ Ajustes de Windows**: Toggle de inicio automático al encender el PC (`HKCU\Software\Microsoft\Windows\CurrentVersion\Run`) con un solo clic.

---

## 💳 Endpoints de Integración POS

### 1. `GET | POST /pos/config`
Consulta o actualiza la configuración del terminal de cobro con tarjeta (persiste en `pos_config.json`).
```json
{
  "provider": "TRANSBANK",
  "port": "COM1",
  "baud_rate": 115200
}
```

### 2. `POST /pos/poll`
Envía un comando de verificación (Heartbeat / Ping) al POS para confirmar comunicación serial.

### 3. `POST /pos/sale`
Envía una solicitud de cobro con tarjeta al terminal POS:
```json
// Request
{
  "amount": 15000,
  "ticket": "15066"
}

// Response
{
  "success": true,
  "status": "APPROVED",
  "response_code": "00",
  "amount": 15000,
  "ticket": "15066",
  "authorization_code": "123456",
  "card_type": "DEBITO",
  "card_number": "****1234",
  "card_brand": "REDCOMPRA",
  "voucher_number": "0421",
  "terminal_id": "TBK_OPTICA_01",
  "message": "Operación Aprobada Exitosamente"
}
```

### 4. `POST /pos/close`
Ejecuta el Cierre de Turno y Lote contable en el terminal POS:
```json
{
  "success": true,
  "response_code": "00",
  "message": "Cierre de Lote POS Realizado Exitosamente",
  "date": "2026-11-19 16:15:00"
}
```

---

## 🔄 Inicio Automático con Windows

Para que el servicio arranque silenciosamente cada vez que se enciende el computador de caja:
- **Desde la interfaz web**: Ve a la pestaña **⚙️ Ajustes de Windows** en `http://127.0.0.1:8989/` y activa el interruptor.
- **Desde la bandeja**: Clic derecho en el ícono de la barra de tareas y selecciona `✔ Iniciar con Windows`.
- **Desde la API**: Haz una petición `POST http://127.0.0.1:8989/autostart`.

---

## 👨‍💻 Autor & Soporte

Proyecto desarrollado y mantenido por:

- **Desarrollador**: **Christopher Rivera**
- **GitHub**: [@ChristopherRivera](https://github.com/ChristopherRivera)
- **Repositorio**: [https://github.com/ChristopherRivera/pos-print-agent](https://github.com/ChristopherRivera/pos-print-agent)
- **Especialidad**: Desarrollo de software empresarial, ERP para ópticas, facturación electrónica DTE (SII Chile) e integración de hardware de punto de venta (POS).

Para consultas comerciales, soporte o colaboración en el proyecto, puedes contactar directamente a través del perfil de GitHub o abrir un *Issue* en el repositorio.

---

## 📄 Licencia

Este proyecto se distribuye bajo la Licencia **MIT**. Consulta el archivo `LICENSE` para más detalles. Eres libre de utilizarlo, modificarlo y distribuirlo comercialmente.
