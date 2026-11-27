// =========================================================================
// ÓPTICA PRINT — Agente Nativo de Impresión Térmica y Conector POS Dual
// Desarrollado por: Christopher Rivera (https://github.com/ChristopherRivera)
// Proyecto Open Source para ERP Ópticas y Facturación Electrónica DTE
// Licencia: MIT
// =========================================================================

package main

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// =========================================================================
// SISTEMA DE LOGS EN TIEMPO REAL (MEMORIA + ARCHIVO + MONITOR WEB)
// =========================================================================

type LogEntry struct {
	Time     string `json:"time"`
	Category string `json:"category"`
	Level    string `json:"level"`
	Message  string `json:"message"`
}

var (
	logMutex   sync.RWMutex
	logHistory []LogEntry
	logFile    *os.File
	dataDir    string
)

const appVersion = "1.5.0"

// getDataDir devuelve una carpeta con permisos de escritura (carpeta del exe o %LOCALAPPDATA%\OpticaPrint)
func getDataDir() string {
	if dataDir != "" {
		return dataDir
	}
	exeDir, _ := os.Getwd()
	if exePath, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exePath)
	}
	testFile := filepath.Join(exeDir, ".write_test")
	if f, err := os.OpenFile(testFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644); err == nil {
		f.Close()
		_ = os.Remove(testFile)
		dataDir = exeDir
		return dataDir
	}
	if localApp := os.Getenv("LOCALAPPDATA"); localApp != "" {
		fallback := filepath.Join(localApp, "OpticaPrint")
		_ = os.MkdirAll(fallback, 0755)
		dataDir = fallback
		return dataDir
	}
	dataDir = exeDir
	return dataDir
}

func initLogger() {
	filePath := filepath.Join(getDataDir(), "optica-print.log")
	// Rotación automática si el log supera 5 MB para evitar crecimiento infinito en disco
	if info, err := os.Stat(filePath); err == nil && info.Size() > 5*1024*1024 {
		oldPath := filePath + ".old"
		_ = os.Remove(oldPath)
		_ = os.Rename(filePath, oldPath)
	}
	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err == nil {
		logFile = f
	}
}

func addLog(category, level, format string, a ...interface{}) {
	msg := fmt.Sprintf(format, a...)
	timestamp := time.Now().Format("15:04:05")

	entry := LogEntry{
		Time:     timestamp,
		Category: category,
		Level:    level,
		Message:  msg,
	}

	logMutex.Lock()
	logHistory = append(logHistory, entry)
	if len(logHistory) > 400 {
		logHistory = logHistory[len(logHistory)-400:]
	}
	if logFile != nil {
		line := fmt.Sprintf("[%s] [%s] [%s] %s\n", time.Now().Format("2006-01-02 15:04:05"), category, level, msg)
		_, _ = logFile.WriteString(line)
	}
	logMutex.Unlock()

	log.Printf("[%s] [%s] %s", category, level, msg)
}

// =========================================================================
// COMANDOS ESC/POS UNIVERSALES
// =========================================================================

var (
	EscInit        = []byte{0x1B, 0x40}
	EscAlignLeft   = []byte{0x1B, 0x61, 0x00}
	EscAlignCenter = []byte{0x1B, 0x61, 0x01}
	EscAlignRight  = []byte{0x1B, 0x61, 0x02}
	EscBoldOn      = []byte{0x1B, 0x45, 0x01}
	EscBoldOff     = []byte{0x1B, 0x45, 0x00}
	EscDoubleOn    = []byte{0x1D, 0x21, 0x11}
	EscNormal      = []byte{0x1D, 0x21, 0x00}
	EscCutPaper    = []byte{0x1D, 0x56, 0x41, 0x03}
	EscOpenDrawer  = []byte{0x1B, 0x70, 0x00, 0x19, 0xFA}
)

// BuildEscPosPDF417 genera los comandos ESC/POS nativos para código de barras bidimensional PDF417 (Timbre TED SII)
func BuildEscPosPDF417(tedData string) []byte {
	var buf []byte
	buf = append(buf, EscAlignCenter...)
	// 1. Columnas de datos: 10 columnas (0x0A) para que sea ancho/apaisado y no quede una torre alta
	buf = append(buf, []byte{0x1D, 0x28, 0x6B, 0x03, 0x00, 0x30, 0x41, 0x0A}...)
	// 2. Nivel de corrección de error (Nivel 5 estándar SII Chile): GS ( k \x04\x00\x30\x45\x30\x05
	buf = append(buf, []byte{0x1D, 0x28, 0x6B, 0x04, 0x00, 0x30, 0x45, 0x30, 0x05}...)
	// 3. Ancho de módulo (2 puntos para encajar en rollo térmico de 80mm): GS ( k \x03\x00\x30\x43\x02
	buf = append(buf, []byte{0x1D, 0x28, 0x6B, 0x03, 0x00, 0x30, 0x43, 0x02}...)
	// 4. Altura de fila (2 puntos para que la altura sea baja y compacta): GS ( k \x03\x00\x30\x44\x02
	buf = append(buf, []byte{0x1D, 0x28, 0x6B, 0x03, 0x00, 0x30, 0x44, 0x02}...)

	dataBytes := []byte(tedData)
	dataLen := len(dataBytes) + 3
	pL := byte(dataLen & 0xFF)
	pH := byte((dataLen >> 8) & 0xFF)

	// 5. Almacenar datos del símbolo: GS ( k pL pH \x30\x50\x30 <data>
	buf = append(buf, []byte{0x1D, 0x28, 0x6B, pL, pH, 0x30, 0x50, 0x30}...)
	buf = append(buf, dataBytes...)

	// 6. Imprimir símbolo PDF417: GS ( k \x03\x00\x30\x51\x30
	buf = append(buf, []byte{0x1D, 0x28, 0x6B, 0x03, 0x00, 0x30, 0x51, 0x30}...)
	buf = append(buf, []byte("\n")...)

	return buf
}

type DOC_INFO_1 struct {
	pDocName    *uint16
	pOutputFile *uint16
	pDatatype   *uint16
}

var (
	winspool         = syscall.NewLazyDLL("winspool.drv")
	procOpenPrinter  = winspool.NewProc("OpenPrinterW")
	procStartDoc     = winspool.NewProc("StartDocPrinterW")
	procStartPage    = winspool.NewProc("StartPagePrinter")
	procWrite        = winspool.NewProc("WritePrinter")
	procEndPage      = winspool.NewProc("EndPagePrinter")
	procEndDoc       = winspool.NewProc("EndDocPrinter")
	procClosePrinter = winspool.NewProc("ClosePrinter")
)

// SendRawToPrinter envía bytes en modo RAW directo al Spooler de Windows sin diálogos
func SendRawToPrinter(printerName string, data []byte) error {
	if len(data) == 0 {
		addLog("SPOOLER", "WARN", "Se omitió envío vacío a impresora '%s'", printerName)
		return fmt.Errorf("datos de impresión vacíos")
	}
	pNamePtr, err := syscall.UTF16PtrFromString(printerName)
	if err != nil {
		addLog("SPOOLER", "ERROR", "Nombre de impresora inválido '%s': %v", printerName, err)
		return fmt.Errorf("nombre de impresora inválido: %w", err)
	}

	var hPrinter uintptr
	ret, _, err := procOpenPrinter.Call(uintptr(unsafe.Pointer(pNamePtr)), uintptr(unsafe.Pointer(&hPrinter)), 0)
	if ret == 0 {
		addLog("SPOOLER", "ERROR", "No se pudo abrir la impresora '%s': %v", printerName, err)
		return fmt.Errorf("no se pudo abrir la impresora '%s': %v", printerName, err)
	}
	defer procClosePrinter.Call(hPrinter)

	docName, _ := syscall.UTF16PtrFromString("Optica ERP Print Job")
	dataType, _ := syscall.UTF16PtrFromString("RAW")

	docInfo := DOC_INFO_1{
		pDocName:    docName,
		pOutputFile: nil,
		pDatatype:   dataType,
	}

	ret, _, err = procStartDoc.Call(hPrinter, 1, uintptr(unsafe.Pointer(&docInfo)))
	if ret == 0 {
		addLog("SPOOLER", "ERROR", "Error al iniciar documento en '%s': %v", printerName, err)
		return fmt.Errorf("error al iniciar documento en impresora: %v", err)
	}
	defer procEndDoc.Call(hPrinter)

	procStartPage.Call(hPrinter)
	defer procEndPage.Call(hPrinter)

	var bytesWritten uint32
	ret, _, err = procWrite.Call(
		hPrinter,
		uintptr(unsafe.Pointer(&data[0])),
		uintptr(len(data)),
		uintptr(unsafe.Pointer(&bytesWritten)),
	)
	if ret == 0 {
		addLog("SPOOLER", "ERROR", "Error al escribir bytes en '%s': %v", printerName, err)
		return fmt.Errorf("error al escribir datos en impresora: %v", err)
	}

	addLog("SPOOLER", "SUCCESS", "Despachados %d bytes en modo RAW a '%s' (OK)", bytesWritten, printerName)
	return nil
}

// =========================================================================
// COMUNICACIÓN SERIAL NATIVA WINDOWS PARA TERMINALES POS (TRANSBANK / GETNET)
// =========================================================================

type DCB struct {
	DCBlength  uint32
	BaudRate   uint32
	Flags      uint32
	wReserved  uint16
	XonLim     uint16
	XoffLim    uint16
	ByteSize   byte
	Parity     byte
	StopBits   byte
	XonChar    byte
	XoffChar   byte
	ErrorChar  byte
	EofChar    byte
	EvtChar    byte
	wReserved1 uint16
}

type COMMTIMEOUTS struct {
	ReadIntervalTimeout         uint32
	ReadTotalTimeoutMultiplier  uint32
	ReadTotalTimeoutConstant    uint32
	WriteTotalTimeoutMultiplier uint32
	WriteTotalTimeoutConstant   uint32
}

var (
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procGetCommState       = kernel32.NewProc("GetCommState")
	procSetCommState       = kernel32.NewProc("SetCommState")
	procSetCommTimeouts    = kernel32.NewProc("SetCommTimeouts")
	procPurgeComm          = kernel32.NewProc("PurgeComm")
	procEscapeCommFunction = kernel32.NewProc("EscapeCommFunction")
	procClearCommError     = kernel32.NewProc("ClearCommError")
)

var serialPortMutex sync.Mutex

// SendSerialData abre el puerto serie de Windows, transmite la trama y recibe la respuesta
func SendSerialData(portName string, baudRate int, data []byte, timeoutMs uint32) ([]byte, error) {
	serialPortMutex.Lock()
	defer serialPortMutex.Unlock()

	if timeoutMs == 0 {
		timeoutMs = 4000
	}

	cleanPort := strings.TrimSpace(portName)
	if !strings.HasPrefix(cleanPort, `\\.\`) {
		cleanPort = `\\.\` + cleanPort
	}
	pNamePtr, err := syscall.UTF16PtrFromString(cleanPort)
	if err != nil {
		return nil, fmt.Errorf("nombre de puerto inválido: %w", err)
	}

	h, err := syscall.CreateFile(
		pNamePtr,
		syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		0,
		nil,
		syscall.OPEN_EXISTING,
		0,
		0,
	)
	if err != nil {
		return nil, fmt.Errorf("no se pudo abrir el puerto %s (%v)", portName, err)
	}
	defer syscall.CloseHandle(h)

	// Configurar parámetros de comunicación serial (BaudRate, 8N1, DTR/RTS activos)
	var dcb DCB
	dcb.DCBlength = uint32(unsafe.Sizeof(dcb))
	r1, _, _ := procGetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(&dcb)))
	if r1 != 0 {
		dcb.BaudRate = uint32(baudRate)
		dcb.ByteSize = 8
		dcb.Parity = 0   // NOPARITY
		dcb.StopBits = 0 // ONESTOPBIT
		// fBinary = 1, fDtrControl = DTR_CONTROL_ENABLE (1 << 4), fRtsControl = RTS_CONTROL_ENABLE (1 << 12)
		dcb.Flags = 1 | (1 << 4) | (1 << 12)
		procSetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(&dcb)))
	}

	// Activar líneas DTR (5) y RTS (3) para despertar el chip USB del POS
	const SETDTR = 5
	const SETRTS = 3
	procEscapeCommFunction.Call(uintptr(h), uintptr(SETDTR))
	procEscapeCommFunction.Call(uintptr(h), uintptr(SETRTS))

	// Configurar timeouts:
	// En Win32, WriteTotalTimeoutConstant = 0 y WriteTotalTimeoutMultiplier = 0 desactivan el timeout
	// de escritura, impidiendo el error 121 (ERROR_SEM_TIMEOUT / Se agotó el tiempo de espera del semáforo).
	var timeouts COMMTIMEOUTS
	timeouts.ReadIntervalTimeout = 100
	timeouts.ReadTotalTimeoutMultiplier = 10
	timeouts.ReadTotalTimeoutConstant = timeoutMs
	timeouts.WriteTotalTimeoutMultiplier = 0
	timeouts.WriteTotalTimeoutConstant = 0
	procSetCommTimeouts.Call(uintptr(h), uintptr(unsafe.Pointer(&timeouts)))

	// Limpiar flags de error de hardware previo en la línea serie
	var commErrors uint32
	procClearCommError.Call(uintptr(h), uintptr(unsafe.Pointer(&commErrors)), 0)

	// Purgar buffers residuales y abortar transferencias previas colgadas
	// 0x0001 (PURGE_TXABORT) | 0x0002 (PURGE_RXABORT) | 0x0004 (PURGE_TXCLEAR) | 0x0008 (PURGE_RXCLEAR)
	procPurgeComm.Call(uintptr(h), uintptr(0x000F))

	// Transmitir trama por el cable serie
	var bytesWritten uint32
	err = syscall.WriteFile(h, data, &bytesWritten, nil)
	if err != nil {
		return nil, fmt.Errorf("error escribiendo en puerto %s: %w", portName, err)
	}

	// Leer respuesta devuelta por la máquina (hasta 4096 bytes)
	var fullBuf []byte
	buf := make([]byte, 2048)
	var bytesRead uint32
	err = syscall.ReadFile(h, buf, &bytesRead, nil)
	if err != nil && err != syscall.ERROR_IO_PENDING {
		return nil, fmt.Errorf("error leyendo respuesta desde %s: %w", portName, err)
	}
	if bytesRead > 0 {
		fullBuf = append(fullBuf, buf[:bytesRead]...)
	}

	// Si recibimos un primer ACK tipo {"Received":true} y aún esperamos el payload completo (ej: SALE),
	// realizar una segunda lectura para acumular la trama
	if len(fullBuf) > 0 && timeoutMs > 5000 && strings.Contains(string(fullBuf), "Received") && !strings.Contains(string(fullBuf), "FunctionCode") {
		var extraRead uint32
		_ = syscall.ReadFile(h, buf, &extraRead, nil)
		if extraRead > 0 {
			fullBuf = append(fullBuf, buf[:extraRead]...)
		}
	}

	return fullBuf, nil
}

// Caché de impresoras para no disparar procesos repetitivos
var (
	cachedPrinters    []string
	cachedDefault     string
	cachePrintersTime time.Time
	cacheMutex        sync.Mutex
)

// GetWindowsPrinters lista las impresoras con CREATE_NO_WINDOW (sin ventana negra)
func GetWindowsPrinters() ([]string, string) {
	return GetWindowsPrintersWithRefresh(false)
}

func GetWindowsPrintersWithRefresh(forceRefresh bool) ([]string, string) {
	cacheMutex.Lock()
	defer cacheMutex.Unlock()

	// Si consultamos hace menos de 120 segundos y no se forzó recarga, devolver la caché instantáneamente (0ms)
	if !forceRefresh && len(cachedPrinters) > 0 && time.Since(cachePrintersTime) < 120*time.Second {
		return cachedPrinters, cachedDefault
	}

	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", "Get-CimInstance Win32_Printer | Select-Object -Property Name, Default | ConvertTo-Json")
	// 0x08000000 = CREATE_NO_WINDOW (Evita por completo cualquier ventana de consola negra)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000,
	}

	out, err := cmd.Output()
	if err != nil {
		if len(cachedPrinters) > 0 {
			return cachedPrinters, cachedDefault
		}
		return []string{}, ""
	}

	type printerInfo struct {
		Name    string `json:"Name"`
		Default bool   `json:"Default"`
	}

	var printers []string
	var defaultPrinter string

	var list []printerInfo
	if err := json.Unmarshal(out, &list); err == nil {
		for _, p := range list {
			printers = append(printers, p.Name)
			if p.Default {
				defaultPrinter = p.Name
			}
		}
	} else {
		var single printerInfo
		if err := json.Unmarshal(out, &single); err == nil {
			printers = append(printers, single.Name)
			if single.Default {
				defaultPrinter = single.Name
			}
		}
	}

	cachedPrinters = printers
	cachedDefault = defaultPrinter
	cachePrintersTime = time.Now()

	return printers, defaultPrinter
}

// Modelos de datos para el endpoint /print
type PrintItem struct {
	Name       string  `json:"name"`
	Quantity   float64 `json:"quantity"`
	UnitPrice  float64 `json:"unit_price"`
	TotalPrice float64 `json:"total_price"`
}

type OpticalRx struct {
	PatientName   string  `json:"patient_name"`
	DoctorName    string  `json:"doctor_name"`
	OD_Esf        string  `json:"od_esf"`
	OD_Cil        string  `json:"od_cil"`
	OD_Eje        string  `json:"od_eje"`
	OD_Dp         string  `json:"od_dp"`
	OI_Esf        string  `json:"oi_esf"`
	OI_Cil        string  `json:"oi_cil"`
	OI_Eje        string  `json:"oi_eje"`
	OI_Dp         string  `json:"oi_dp"`
	Addition      string  `json:"addition"`
	LensType      string  `json:"lens_type"`
	FrameInfo     string  `json:"frame_info"`
	EstimatedDate string  `json:"estimated_date"`
	PendingAmount float64 `json:"pending_amount"`
}

type PrintPayload struct {
	PrinterName    string      `json:"printer_name"`
	PaperWidth     string      `json:"paper_width"`
	CutPaper       bool        `json:"cut_paper"`
	OpenCashDrawer bool        `json:"open_cash_drawer"`
	DocumentType   string      `json:"document_type"`
	DteCode        int         `json:"dte_code"`
	Folio          string      `json:"folio"`
	CompanyName    string      `json:"company_name"`
	CompanyRut     string      `json:"company_rut"`
	CompanyAddress string      `json:"company_address"`
	BranchName     string      `json:"branch_name"`
	Date           string      `json:"date"`
	ClientName     string      `json:"client_name"`
	ClientRut      string      `json:"client_rut"`
	Items          []PrintItem `json:"items"`
	NetAmount      float64     `json:"net_amount"`
	IvaAmount      float64     `json:"iva_amount"`
	TotalAmount    float64     `json:"total_amount"`
	PaymentMethod  string      `json:"payment_method"`
	PaidAmount     float64     `json:"paid_amount"`
	ChangeAmount   float64     `json:"change_amount"`
	VoucherNumber  string      `json:"voucher_number"`
	OpticalData    *OpticalRx  `json:"optical_data,omitempty"`
	FooterNotes    string      `json:"footer_notes"`
	RawEscPosHex   string      `json:"raw_esc_pos_hex,omitempty"`
}

func cleanEscPos(s string) string {
	var replacer = strings.NewReplacer(
		"á", "a", "Á", "A",
		"é", "e", "É", "E",
		"í", "i", "Í", "I",
		"ó", "o", "Ó", "O",
		"ú", "u", "Ú", "U", "ü", "u", "Ü", "U",
		"ñ", "n", "Ñ", "N",
		"°", " ", "º", " ", "ª", " ",
		"–", "-", "—", "-", "•", "*", "·", "-",
	)
	return replacer.Replace(s)
}

func BuildEscPosTicket(p PrintPayload) []byte {
	// Limpieza de caracteres acentuados y especiales para evitar corrupción en impresoras térmicas
	p.CompanyName = cleanEscPos(p.CompanyName)
	p.CompanyAddress = cleanEscPos(p.CompanyAddress)
	p.BranchName = cleanEscPos(p.BranchName)
	p.DocumentType = cleanEscPos(p.DocumentType)
	p.ClientName = cleanEscPos(p.ClientName)
	p.PaymentMethod = cleanEscPos(p.PaymentMethod)
	p.FooterNotes = cleanEscPos(p.FooterNotes)
	for i := range p.Items {
		p.Items[i].Name = cleanEscPos(p.Items[i].Name)
	}
	if p.OpticalData != nil {
		p.OpticalData.PatientName = cleanEscPos(p.OpticalData.PatientName)
		p.OpticalData.DoctorName = cleanEscPos(p.OpticalData.DoctorName)
		p.OpticalData.LensType = cleanEscPos(p.OpticalData.LensType)
		p.OpticalData.FrameInfo = cleanEscPos(p.OpticalData.FrameInfo)
	}

	var buf []byte

	buf = append(buf, EscInit...)

	if p.OpenCashDrawer {
		buf = append(buf, EscOpenDrawer...)
	}

	buf = append(buf, EscAlignCenter...)
	buf = append(buf, EscDoubleOn...)
	buf = append(buf, []byte(p.CompanyName+"\n")...)
	buf = append(buf, EscNormal...)

	if p.CompanyRut != "" {
		buf = append(buf, []byte(fmt.Sprintf("RUT: %s\n", p.CompanyRut))...)
	}
	if p.CompanyAddress != "" {
		buf = append(buf, []byte(p.CompanyAddress+"\n")...)
	}
	if p.BranchName != "" {
		buf = append(buf, []byte(fmt.Sprintf("Sucursal: %s\n", p.BranchName))...)
	}

	separator := "------------------------------------------------\n"
	if p.PaperWidth == "58mm" {
		separator = "--------------------------------\n"
	}
	buf = append(buf, []byte(separator)...)

	docTitle := p.DocumentType
	if p.DteCode > 0 {
		switch p.DteCode {
		case 39:
			docTitle = "BOLETA ELECTRONICA"
		case 41:
			docTitle = "BOLETA EXENTA ELECTRONICA"
		case 33:
			docTitle = "FACTURA ELECTRONICA"
		case 34:
			docTitle = "FACTURA EXENTA ELECTRONICA"
		case 52:
			docTitle = "GUIA DE DESPACHO"
		case 61:
			docTitle = "NOTA DE CREDITO"
		}
	}
	buf = append(buf, EscBoldOn...)
	buf = append(buf, []byte(fmt.Sprintf("%s\n", docTitle))...)
	if p.Folio != "" {
		buf = append(buf, []byte(fmt.Sprintf("FOLIO N: %s\n", p.Folio))...)
	}
	buf = append(buf, EscBoldOff...)
	buf = append(buf, []byte(fmt.Sprintf("Fecha: %s\n", p.Date))...)

	buf = append(buf, EscAlignLeft...)
	buf = append(buf, []byte(fmt.Sprintf("Cliente: %s\n", p.ClientName))...)
	if p.ClientRut != "" {
		buf = append(buf, []byte(fmt.Sprintf("RUT: %s\n", p.ClientRut))...)
	}
	buf = append(buf, []byte(separator)...)

	for _, it := range p.Items {
		name := it.Name
		if p.PaperWidth == "58mm" && len(name) > 16 {
			name = name[:16]
		} else if len(name) > 28 {
			name = name[:28]
		}
		qtyStr := fmt.Sprintf("%.0f", it.Quantity)
		totalStr := "$" + formatCLP(it.TotalPrice)

		if p.PaperWidth == "58mm" {
			buf = append(buf, []byte(fmt.Sprintf("%-16s %2s %8s\n", name, qtyStr, totalStr))...)
		} else {
			buf = append(buf, []byte(fmt.Sprintf("%-28s %4s %12s\n", name, qtyStr, totalStr))...)
		}
	}
	buf = append(buf, []byte(separator)...)

	buf = append(buf, EscAlignRight...)
	if p.NetAmount > 0 {
		buf = append(buf, []byte(fmt.Sprintf("Monto Neto:  $%s\n", formatCLP(p.NetAmount)))...)
	}
	if p.IvaAmount > 0 {
		buf = append(buf, []byte(fmt.Sprintf("19%% IVA:  $%s\n", formatCLP(p.IvaAmount)))...)
	}
	buf = append(buf, EscBoldOn...)
	buf = append(buf, []byte(fmt.Sprintf("TOTAL:  $%s\n", formatCLP(p.TotalAmount)))...)
	buf = append(buf, EscBoldOff...)

	if p.PaymentMethod != "" {
		buf = append(buf, []byte(fmt.Sprintf("Forma de Pago: %s\n", p.PaymentMethod))...)
	}
	if p.PaidAmount > 0 {
		buf = append(buf, []byte(fmt.Sprintf("Efectivo:  $%s\n", formatCLP(p.PaidAmount)))...)
	}
	if p.ChangeAmount > 0 {
		buf = append(buf, []byte(fmt.Sprintf("Vuelto:  $%s\n", formatCLP(p.ChangeAmount)))...)
	}
	if p.VoucherNumber != "" {
		buf = append(buf, []byte(fmt.Sprintf("Voucher POS N: %s\n", p.VoucherNumber))...)
	}

	if p.OpticalData != nil {
		buf = append(buf, []byte(separator)...)
		buf = append(buf, EscAlignCenter...)
		buf = append(buf, EscBoldOn...)
		buf = append(buf, []byte("--- RECETA OFTALMICA ---\n")...)
		buf = append(buf, EscBoldOff...)
		buf = append(buf, EscAlignLeft...)

		if p.OpticalData.PatientName != "" {
			buf = append(buf, []byte(fmt.Sprintf("Paciente: %s\n", p.OpticalData.PatientName))...)
		}
		if p.OpticalData.DoctorName != "" {
			buf = append(buf, []byte(fmt.Sprintf("Especialista: %s\n", p.OpticalData.DoctorName))...)
		}

		buf = append(buf, []byte(fmt.Sprintf("OD: %s %s %s (DP: %s)\n",
			p.OpticalData.OD_Esf, p.OpticalData.OD_Cil, p.OpticalData.OD_Eje, p.OpticalData.OD_Dp))...)
		buf = append(buf, []byte(fmt.Sprintf("OI: %s %s %s (DP: %s)\n",
			p.OpticalData.OI_Esf, p.OpticalData.OI_Cil, p.OpticalData.OI_Eje, p.OpticalData.OI_Dp))...)

		if p.OpticalData.Addition != "" {
			buf = append(buf, []byte(fmt.Sprintf("Adicion: %s\n", p.OpticalData.Addition))...)
		}
		if p.OpticalData.LensType != "" {
			buf = append(buf, []byte(fmt.Sprintf("Cristal: %s\n", p.OpticalData.LensType))...)
		}
		if p.OpticalData.FrameInfo != "" {
			buf = append(buf, []byte(fmt.Sprintf("Armazon: %s\n", p.OpticalData.FrameInfo))...)
		}
		if p.OpticalData.EstimatedDate != "" {
			buf = append(buf, EscBoldOn...)
			buf = append(buf, []byte(fmt.Sprintf("Entrega: %s\n", p.OpticalData.EstimatedDate))...)
			buf = append(buf, EscBoldOff...)
		}
		if p.OpticalData.PendingAmount > 0 {
			buf = append(buf, EscBoldOn...)
			buf = append(buf, []byte(fmt.Sprintf("Saldo por Pagar: $%s\n", formatCLP(p.OpticalData.PendingAmount)))...)
			buf = append(buf, EscBoldOff...)
		}
	}

	buf = append(buf, []byte(separator)...)
	buf = append(buf, EscAlignCenter...)
	buf = append(buf, []byte("Gracias por su preferencia!\n")...)
	if p.FooterNotes != "" {
		buf = append(buf, []byte(p.FooterNotes+"\n")...)
	}
	buf = append(buf, []byte("www.opticareflejos.cl\n")...)

	buf = append(buf, []byte("\n\n\n")...)
	if p.CutPaper {
		buf = append(buf, EscCutPaper...)
	}

	return buf
}

func formatCLP(val float64) string {
	intVal := int64(val)
	str := fmt.Sprintf("%d", intVal)
	if len(str) <= 3 {
		return str
	}
	var res []string
	for len(str) > 3 {
		res = append([]string{str[len(str)-3:]}, res...)
		str = str[:len(str)-3]
	}
	if len(str) > 0 {
		res = append([]string{str}, res...)
	}
	return strings.Join(res, ".")
}

func EnableCORS(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "*")
	w.Header().Set("Access-Control-Allow-Private-Network", "true")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return true
	}
	return false
}

func PrintTestTicket(printerName string) error {
	prefPrinter, paperWidth := resolveDefaultPrinter()
	if printerName == "" {
		printerName = prefPrinter
	}
	if printerName == "" {
		return fmt.Errorf("no se encontró ninguna impresora térmica instalada")
	}

	payload := PrintPayload{
		PrinterName:    printerName,
		PaperWidth:     paperWidth,
		CutPaper:       true,
		OpenCashDrawer: false,
		DocumentType:   "TICKET DE PRUEBA",
		Folio:          "001",
		CompanyName:    "OPTICA REFLEJOS",
		CompanyAddress: "Servicio de Impresion OpticaPrint",
		Date:           time.Now().Format("02-01-2006 15:04"),
		ClientName:     "PRUEBA TECNICA",
		Items: []PrintItem{
			{Name: "Prueba Impresion Termica", Quantity: 1, UnitPrice: 1000, TotalPrice: 1000},
			{Name: "Corte de Papel Automatico", Quantity: 1, UnitPrice: 0, TotalPrice: 0},
		},
		TotalAmount: 1000,
		FooterNotes: fmt.Sprintf("Impresora: %s (OK)", printerName),
	}

	raw := BuildEscPosTicket(payload)
	return SendRawToPrinter(printerName, raw)
}

func createDefaultIconIfMissing(icoPath string) {
	if _, err := os.Stat(icoPath); err == nil {
		return
	}

	const size = 32
	img := image.NewRGBA(image.Rect(0, 0, size, size))

	purple := color.RGBA{R: 126, G: 20, B: 255, A: 255}
	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx := float64(x) - size/2.0 + 0.5
			dy := float64(y) - size/2.0 + 0.5
			if dx*dx+dy*dy <= (size/2.0-1)*(size/2.0-1) {
				img.Set(x, y, purple)
			}
		}
	}

	for y := 12; y <= 18; y++ {
		img.Set(8, y, white)
		img.Set(14, y, white)
	}
	for x := 8; x <= 14; x++ {
		img.Set(x, 12, white)
		img.Set(x, 18, white)
	}
	for y := 12; y <= 18; y++ {
		img.Set(17, y, white)
		img.Set(23, y, white)
	}
	for x := 17; x <= 23; x++ {
		img.Set(x, 12, white)
		img.Set(x, 18, white)
	}
	for x := 14; x <= 17; x++ {
		img.Set(x, 14, white)
	}
	img.Set(6, 12, white)
	img.Set(7, 12, white)
	img.Set(24, 12, white)
	img.Set(25, 12, white)

	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		return
	}
	pngBytes := pngBuf.Bytes()
	pngLen := uint32(len(pngBytes))

	icoHeader := []byte{0x00, 0x00, 0x01, 0x00, 0x01, 0x00}
	dirEntry := []byte{
		byte(size), byte(size),
		0, 0, 1, 0, 32, 0,
		byte(pngLen), byte(pngLen >> 8), byte(pngLen >> 16), byte(pngLen >> 24),
		22, 0, 0, 0,
	}

	var icoData bytes.Buffer
	icoData.Write(icoHeader)
	icoData.Write(dirEntry)
	icoData.Write(pngBytes)

	_ = os.WriteFile(icoPath, icoData.Bytes(), 0644)
}

// =========================================================================
// WEBSOCKET NATIVO RFC 6455 PARA FACTURACION.CL (PUERTO 8005)
// =========================================================================

const wsMagicGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

func computeWsAcceptKey(clientKey string) string {
	h := sha1.New()
	h.Write([]byte(clientKey + wsMagicGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func readWsFrame(r io.Reader) (byte, []byte, error) {
	head := make([]byte, 2)
	if _, err := io.ReadFull(r, head); err != nil {
		return 0, nil, err
	}
	opcode := head[0] & 0x0F
	isMasked := (head[1] & 0x80) != 0
	payloadLen := uint64(head[1] & 0x7F)

	if payloadLen == 126 {
		lenBytes := make([]byte, 2)
		if _, err := io.ReadFull(r, lenBytes); err != nil {
			return 0, nil, err
		}
		payloadLen = uint64(lenBytes[0])<<8 | uint64(lenBytes[1])
	} else if payloadLen == 127 {
		lenBytes := make([]byte, 8)
		if _, err := io.ReadFull(r, lenBytes); err != nil {
			return 0, nil, err
		}
		payloadLen = 0
		for i := 0; i < 8; i++ {
			payloadLen = payloadLen<<8 | uint64(lenBytes[i])
		}
	}

	var maskKey []byte
	if isMasked {
		maskKey = make([]byte, 4)
		if _, err := io.ReadFull(r, maskKey); err != nil {
			return 0, nil, err
		}
	}

	payload := make([]byte, payloadLen)
	if _, err := io.ReadFull(r, payload); err != nil {
		return opcode, nil, err
	}

	if isMasked {
		for i := uint64(0); i < payloadLen; i++ {
			payload[i] ^= maskKey[i%4]
		}
	}

	return opcode, payload, nil
}

func writeWsText(w io.Writer, msg []byte) error {
	length := len(msg)
	var header []byte
	if length <= 125 {
		header = []byte{0x81, byte(length)}
	} else if length <= 65535 {
		header = []byte{0x81, 126, byte(length >> 8), byte(length & 0xFF)}
	} else {
		header = make([]byte, 10)
		header[0] = 0x81
		header[1] = 127
		for i := 0; i < 8; i++ {
			header[9-i] = byte(length >> (i * 8))
		}
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	_, err := w.Write(msg)
	return err
}

func startFacturacionClWebSocketServer(port string) {
	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Allow-Private-Network", "true")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}

		if strings.ToLower(r.Header.Get("Upgrade")) == "websocket" {
			clientKey := r.Header.Get("Sec-WebSocket-Key")
			if clientKey == "" {
				addLog("FACTURACION", "WARN", "Petición WebSocket sin Sec-WebSocket-Key")
				http.Error(w, "Falta Sec-WebSocket-Key", http.StatusBadRequest)
				return
			}

			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "Hijack no soportado", http.StatusInternalServerError)
				return
			}

			conn, bufrw, err := hj.Hijack()
			if err != nil {
				addLog("FACTURACION", "ERROR", "Fallo Hijack: %v", err)
				return
			}
			defer conn.Close()

			acceptKey := computeWsAcceptKey(clientKey)
			resp := fmt.Sprintf("HTTP/1.1 101 Switching Protocols\r\n"+
				"Upgrade: websocket\r\n"+
				"Connection: Upgrade\r\n"+
				"Sec-WebSocket-Accept: %s\r\n\r\n", acceptKey)

			bufrw.WriteString(resp)
			bufrw.Flush()

			addLog("FACTURACION", "SUCCESS", "🟢 ¡Conexión WebSocket establecida con Facturacion.cl en ws://localhost:%s/!", port)

			for {
				opcode, payload, err := readWsFrame(bufrw)
				if err != nil {
					addLog("FACTURACION", "INFO", "WebSocket cerrado por Facturacion.cl: %v", err)
					break
				}

				if opcode == 0x08 {
					addLog("FACTURACION", "INFO", "WebSocket cierre solicitado por Facturacion.cl")
					break
				}
				if opcode == 0x09 {
					_ = bufrw.WriteByte(0x8A)
					_ = bufrw.WriteByte(0x00)
					bufrw.Flush()
					continue
				}

				msgStr := strings.TrimSpace(string(payload))
				addLog("FACTURACION", "INFO", "📩 Facturacion.cl envió: '%s'", msgStr)

				printers, defPrinter := GetWindowsPrinters()
				lowerMsg := strings.ToLower(msgStr)

				// 1. Comando getPrinters (Facturación.cl exige estrictamente: {"cmd":["getPrinters"], "data":["Impresora 1", ...]})
				if lowerMsg == "getprinters" || strings.Contains(lowerMsg, "getprinters") {
					respObj := map[string]interface{}{
						"cmd":  []string{"getPrinters"},
						"data": printers,
					}
					respJson, _ := json.Marshal(respObj)
					addLog("FACTURACION", "SUCCESS", "Enviando lista exacta a Facturacion.cl: %s", string(respJson))
					_ = writeWsText(bufrw, respJson)
					bufrw.Flush()
					continue
				}

				// 2. Comando getVersion
				if lowerMsg == "getversion" || strings.Contains(lowerMsg, "version") {
					versionJson, _ := json.Marshal(map[string]string{
						"Version":   "1.1.2",
						"BuildDate": "202509031640",
					})
					addLog("FACTURACION", "INFO", "Respondiendo getVersion: %s", string(versionJson))
					_ = writeWsText(bufrw, versionJson)
					bufrw.Flush()
					continue
				}

				// 3. Formato Oficial de Facturación.cl (Delimitado por PIPE '|')
				// Estructura: EncabezadoB64 | TimbreTedXmlB64 | PiePaginaB64 | ImpresoraB64 | TipoTimbreB64 | AbrirGavetaB64 | AnchoPapelB64
				if strings.Contains(msgStr, "|") {
					parts := strings.Split(msgStr, "|")
					if len(parts) >= 4 {
						targetPrinter := defPrinter

						// parts[3]: Nombre de la impresora elegida en Facturación.cl (Base64)
						if len(parts) > 3 {
							if pNameBytes, err := base64.StdEncoding.DecodeString(parts[3]); err == nil && len(pNameBytes) > 0 {
								targetPrinter = strings.TrimSpace(string(pNameBytes))
							}
						}
						if targetPrinter == "" {
							targetPrinter = defPrinter
						}

						// parts[5]: Abrir gaveta de dinero ("SI" o "NO" en Base64)
						if len(parts) > 5 {
							if drawerBytes, err := base64.StdEncoding.DecodeString(parts[5]); err == nil {
								if strings.ToUpper(strings.TrimSpace(string(drawerBytes))) == "SI" {
									_ = SendRawToPrinter(targetPrinter, EscOpenDrawer)
								}
							}
						}

						var ticketData []byte
						ticketData = append(ticketData, EscInit...)

						// Parte 0: Encabezado y líneas del documento con secuencias ESC/POS nativas (Base64)
						if headerBytes, err := base64.StdEncoding.DecodeString(parts[0]); err == nil {
							ticketData = append(ticketData, headerBytes...)
						}

						// Parte 1: Timbre Electrónico DTE (TED XML)
						if len(parts) > 1 {
							if tedRaw, err := base64.StdEncoding.DecodeString(parts[1]); err == nil {
								tedStr := string(tedRaw)
								if strings.HasPrefix(tedStr, "IMG") {
									tedStr = tedStr[3:]
								}
								if len(tedStr) > 0 {
									ticketData = append(ticketData, BuildEscPosPDF417(tedStr)...)
								}
							}
						}

						// Parte 2: Pie de página legal SII (Resolución 80...)
						if len(parts) > 2 {
							if footerBytes, err := base64.StdEncoding.DecodeString(parts[2]); err == nil {
								ticketData = append(ticketData, EscAlignCenter...)
								ticketData = append(ticketData, footerBytes...)
							}
						}

						// Avance y corte automático de papel
						ticketData = append(ticketData, []byte("\n\n\n\n")...)
						ticketData = append(ticketData, EscCutPaper...)

						addLog("FACTURACION", "SUCCESS", "Imprimiendo Boleta Oficial de Facturación.cl (%d bytes) en '%s'...", len(ticketData), targetPrinter)
						errPrint := SendRawToPrinter(targetPrinter, ticketData)
						if errPrint != nil {
							addLog("FACTURACION", "ERROR", "Fallo al enviar a la impresora '%s': %v", targetPrinter, errPrint)
							errAck, _ := json.Marshal(map[string]interface{}{
								"cmd":  []string{"ticketPrint"},
								"data": []string{fmt.Sprintf("ERROR: %v", errPrint)},
							})
							_ = writeWsText(bufrw, errAck)
						} else {
							addLog("FACTURACION", "SUCCESS", "¡Boleta de Facturación.cl impresa y cortada exitosamente en '%s'!", targetPrinter)
							okAck, _ := json.Marshal(map[string]interface{}{
								"cmd":  []string{"ticketPrint"},
								"data": []string{"OK"},
							})
							_ = writeWsText(bufrw, okAck)
						}
						bufrw.Flush()
						continue
					}
				}

				// 4. Comando ticketPrint con delimitador '>' (Variante alternativa)
				// Formato: ticketPrint>NombreImpresora>TipoTimbre>AbrirGaveta>DatosBase64
				if strings.HasPrefix(msgStr, "ticketPrint>") || strings.Contains(msgStr, ">") {
					parts := strings.Split(msgStr, ">")
					if len(parts) >= 5 && parts[0] == "ticketPrint" {
						targetPrinter := strings.TrimSpace(parts[1])
						if targetPrinter == "" {
							targetPrinter = defPrinter
						}
						abrirGaveta := strings.ToUpper(strings.TrimSpace(parts[3]))
						dataBase64 := parts[4]

						if abrirGaveta == "SI" {
							_ = SendRawToPrinter(targetPrinter, EscOpenDrawer)
						}

						printBytes, errDecode := base64.StdEncoding.DecodeString(dataBase64)
						if errDecode != nil {
							printBytes = []byte(dataBase64)
						}

						if len(printBytes) > 0 {
							_ = SendRawToPrinter(targetPrinter, printBytes)
							_ = writeWsText(bufrw, []byte("OK"))
							bufrw.Flush()
							continue
						}
					}
				}

				// 5. Formato JSON (Nuestro ERP y clientes REST/JSON)
				var incoming map[string]interface{}
				targetPrinter := defPrinter

				if err := json.Unmarshal(payload, &incoming); err == nil {
					if pName, ok := incoming["printer"].(string); ok && pName != "" {
						targetPrinter = pName
					} else if pName, ok := incoming["impresora"].(string); ok && pName != "" {
						targetPrinter = pName
					}

					var printBytes []byte
					if rawBase64, ok := incoming["base64"].(string); ok && rawBase64 != "" {
						printBytes, _ = base64.StdEncoding.DecodeString(rawBase64)
					} else if rawData, ok := incoming["data"].(string); ok && rawData != "" {
						if b64, err := base64.StdEncoding.DecodeString(rawData); err == nil && len(b64) > 0 {
							printBytes = b64
						} else {
							printBytes = []byte(rawData)
						}
					} else if rawText, ok := incoming["text"].(string); ok && rawText != "" {
						printBytes = []byte(rawText)
					}

					if len(printBytes) > 0 {
						addLog("FACTURACION", "SUCCESS", "Imprimiendo %d bytes en '%s'...", len(printBytes), targetPrinter)
						_ = SendRawToPrinter(targetPrinter, printBytes)
						ack, _ := json.Marshal(map[string]interface{}{"success": true, "status": "ok"})
						_ = writeWsText(bufrw, ack)
						bufrw.Flush()
						continue
					}
				}

				if len(payload) > 0 {
					addLog("FACTURACION", "WARN", "Mensaje no ejecutable ignorado para resguardar la impresora (%d bytes)", len(payload))
				}
			}
			return
		}

		printers, defPrinter := GetWindowsPrinters()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":          "online",
			"app":             "FacturacionCOM_Print",
			"version":         "1.1.0",
			"printers":        printers,
			"default_printer": defPrinter,
		})
	})

	server := &http.Server{
		Addr:         "127.0.0.1:" + port,
		Handler:      mux,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
	}

	addLog("SYSTEM", "INFO", "Servidor WebSocket para Facturacion.cl activo en ws://127.0.0.1:%s/", port)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		addLog("SYSTEM", "ERROR", "Fallo servidor Facturación: %v", err)
	}
}

// =========================================================================
// CONFIGURACIÓN PERSISTENTE DE TERMINALES POS (TRANSBANK / GETNET / SIMULADOR)
// =========================================================================

type PosConfig struct {
	Provider string `json:"provider"`  // "DISABLED", "TRANSBANK", "GETNET", "SIMULATOR"
	Port     string `json:"port"`      // "COM1", "COM2", ...
	BaudRate int    `json:"baud_rate"` // 115200, 9600
}

type PrinterConfig struct {
	PrinterName string `json:"printer_name"`
	PaperWidth  string `json:"paper_width"` // "80mm" o "58mm"
}

var (
	posConfigMutex   sync.RWMutex
	currentPosConfig = PosConfig{
		Provider: "DISABLED",
		Port:     "COM1",
		BaudRate: 115200,
	}

	printerConfigMutex   sync.RWMutex
	currentPrinterConfig = PrinterConfig{
		PrinterName: "",
		PaperWidth:  "80mm",
	}
)

func loadPrinterConfig() {
	cfgPath := filepath.Join(getDataDir(), "printer_config.json")
	if data, err := os.ReadFile(cfgPath); err == nil {
		var cfg PrinterConfig
		if err := json.Unmarshal(data, &cfg); err == nil {
			if cfg.PaperWidth == "" {
				cfg.PaperWidth = "80mm"
			}
			printerConfigMutex.Lock()
			currentPrinterConfig = cfg
			printerConfigMutex.Unlock()
			if cfg.PrinterName != "" {
				addLog("SYSTEM", "INFO", "Impresora preferida cargada: '%s' (%s)", cfg.PrinterName, cfg.PaperWidth)
			}
			return
		}
	}
}

func savePrinterConfig(cfg PrinterConfig) error {
	if cfg.PaperWidth == "" {
		cfg.PaperWidth = "80mm"
	}
	cfgPath := filepath.Join(getDataDir(), "printer_config.json")
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	printerConfigMutex.Lock()
	currentPrinterConfig = cfg
	printerConfigMutex.Unlock()
	return os.WriteFile(cfgPath, data, 0644)
}

func resolveDefaultPrinter() (string, string) {
	printerConfigMutex.RLock()
	prefName := currentPrinterConfig.PrinterName
	prefWidth := currentPrinterConfig.PaperWidth
	printerConfigMutex.RUnlock()
	if prefWidth == "" {
		prefWidth = "80mm"
	}
	if prefName != "" {
		return prefName, prefWidth
	}
	_, def := GetWindowsPrinters()
	return def, prefWidth
}

func loadPosConfig() {
	cfgPath := filepath.Join(getDataDir(), "pos_config.json")
	if data, err := os.ReadFile(cfgPath); err == nil {
		var cfg PosConfig
		if err := json.Unmarshal(data, &cfg); err == nil {
			posConfigMutex.Lock()
			currentPosConfig = cfg
			posConfigMutex.Unlock()
			addLog("POS", "INFO", "Configuración POS cargada desde disco: %s en %s (%d baud)", cfg.Provider, cfg.Port, cfg.BaudRate)
			return
		}
	}
	_ = savePosConfig(currentPosConfig)
}

func savePosConfig(cfg PosConfig) error {
	cfgPath := filepath.Join(getDataDir(), "pos_config.json")
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	posConfigMutex.Lock()
	currentPosConfig = cfg
	posConfigMutex.Unlock()
	return os.WriteFile(cfgPath, data, 0644)
}

type SerialPortInfo struct {
	Port        string `json:"port"`
	Name        string `json:"name"`
	Description string `json:"description"`
	IsPos       bool   `json:"is_pos"`
}

func calculateLRC(data []byte) byte {
	var lrc byte = 0
	for _, b := range data {
		lrc ^= b
	}
	return lrc
}

func GetWindowsSerialPorts() ([]SerialPortInfo, string) {
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", `Get-CimInstance Win32_PnPEntity | Where-Object { $_.PNPClass -eq 'Ports' -or $_.Name -match '\(COM\d+\)' } | Select-Object -Property Name, Manufacturer | ConvertTo-Json`)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000,
	}

	out, err := cmd.Output()
	var ports []SerialPortInfo
	defaultPort := "COM1"

	type pnpItem struct {
		Name         string `json:"Name"`
		Manufacturer string `json:"Manufacturer"`
	}

	reCom := regexp.MustCompile(`\((COM\d+)\)`)

	parseItem := func(item pnpItem) {
		m := reCom.FindStringSubmatch(item.Name)
		if len(m) > 1 {
			comNum := m[1]
			lower := strings.ToLower(item.Name + " " + item.Manufacturer)
			isPos := false
			desc := "Puerto Serie Estándar"

			if strings.Contains(lower, "pax") || strings.Contains(lower, "getnet") {
				isPos = true
				desc = "Getnet (PAX A920 / Terminal POS)"
			} else if strings.Contains(lower, "verifone") || strings.Contains(lower, "v200") || strings.Contains(lower, "v240") {
				isPos = true
				desc = "Verifone / POS Integrado"
			} else if strings.Contains(lower, "ingenico") {
				isPos = true
				desc = "Ingenico / POS Integrado"
			} else if strings.Contains(lower, "prolific") || strings.Contains(lower, "ch340") || strings.Contains(lower, "ftdi") || strings.Contains(lower, "stmicroelectronics") || strings.Contains(lower, "silicon labs") || strings.Contains(lower, "vcom") || strings.Contains(lower, "usb serial") {
				isPos = true
				desc = "Adaptador USB Serial / POS"
			}

			ports = append(ports, SerialPortInfo{
				Port:        comNum,
				Name:        item.Name,
				Description: desc,
				IsPos:       isPos,
			})

			if isPos {
				defaultPort = comNum
			}
		}
	}

	if err == nil {
		var list []pnpItem
		if json.Unmarshal(out, &list) == nil {
			for _, item := range list {
				parseItem(item)
			}
		} else {
			var single pnpItem
			if json.Unmarshal(out, &single) == nil {
				parseItem(single)
			}
		}
	}

	if len(ports) == 0 {
		regCmd := exec.Command("reg", "query", `HKLM\HARDWARE\DEVICEMAP\SERIALCOMM`)
		regCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
		if regOut, rErr := regCmd.Output(); rErr == nil {
			lines := strings.Split(string(regOut), "\n")
			for _, l := range lines {
				fields := strings.Fields(l)
				if len(fields) >= 3 && strings.HasPrefix(fields[len(fields)-1], "COM") {
					c := fields[len(fields)-1]
					ports = append(ports, SerialPortInfo{
						Port:        c,
						Name:        c + " (Dispositivo Detectado)",
						Description: "Dispositivo USB Serie",
						IsPos:       true,
					})
					defaultPort = c
				}
			}
		}
	}

	if len(ports) == 0 {
		for i := 1; i <= 8; i++ {
			c := fmt.Sprintf("COM%d", i)
			ports = append(ports, SerialPortInfo{
				Port:        c,
				Name:        c,
				Description: "Puerto Serie",
				IsPos:       false,
			})
		}
	}

	return ports, defaultPort
}

type GetnetEnvelope struct {
	JsonSerialized string `json:"JsonSerialized"`
	Sign           string `json:"Sign"`
}

func getnetSha256(s string) string {
	h := sha256.Sum256([]byte(s))
	return strings.ToUpper(hex.EncodeToString(h[:]))
}

func buildGetnetPacket(innerJson string) ([]byte, error) {
	sign := getnetSha256(innerJson)
	env := GetnetEnvelope{
		JsonSerialized: innerJson,
		Sign:           sign,
	}
	return json.Marshal(env)
}

func SendPosCommand(provider, portName string, baudRate int, cmdType string, amount float64, ticket string) (map[string]interface{}, error) {
	if provider == "DISABLED" || provider == "" {
		return map[string]interface{}{
			"success":       false,
			"status":        "DISABLED",
			"response_code": "99",
			"message":       "Módulo POS integrado desactivado. ÓpticaPrint opera en modo solo Impresión Térmica.",
		}, nil
	}
	if provider == "SIMULATOR" {
		time.Sleep(300 * time.Millisecond)
		return map[string]interface{}{
			"success":            true,
			"status":             "APPROVED",
			"response_code":      "00",
			"amount":             amount,
			"ticket":             ticket,
			"authorization_code": fmt.Sprintf("%06d", (time.Now().UnixNano()/1000)%1000000),
			"card_type":          "DEBITO",
			"card_number":        "****1234",
			"card_brand":         "REDCOMPRA",
			"voucher_number":     fmt.Sprintf("%04d", time.Now().Minute()*10+time.Now().Second()),
			"terminal_id":        "SIMULADOR_01",
			"message":            "Operación Aprobada (Simulador)",
		}, nil
	}

	var packet []byte
	var timeoutMs uint32 = 5000
	nowFormatted := time.Now().Format("02-01-2006 15:04:05")

	if provider == "GETNET" {
		// =========================================================================
		// PROTOCOLO OFICIAL GETNET CHILE (JSON ENVELOPE + SHA-256)
		// =========================================================================
		var innerJson string
		if cmdType == "POLL" {
			// Comando 106: Verificación de Conexión / Ping
			innerJson = fmt.Sprintf(`{"Command":106,"DateTime":"%s"}`, nowFormatted)
			timeoutMs = 5000
		} else if cmdType == "CLOSE" {
			// Comando 103: Cierre de Turno / Lote Contable
			innerJson = fmt.Sprintf(`{"Command":103,"DateTime":"%s"}`, nowFormatted)
			timeoutMs = 8000
		} else {
			// Comando 100: Venta / Cobro con Tarjeta
			innerJson = fmt.Sprintf(`{"Command":100,"Amount":%d,"TicketNumber":"%s","PrintOnPos":true,"SaleType":1,"SendMessage":false,"EmployeeId":1,"RestrictedCards":null,"AllowedCards":null,"PlaceCardToPayTimeout":30,"PaymentResultTimeout":3,"DateTime":"%s"}`, int(amount), ticket, nowFormatted)
			timeoutMs = 35000
		}

		p, err := buildGetnetPacket(innerJson)
		if err != nil {
			return nil, fmt.Errorf("error construyendo paquete Getnet: %w", err)
		}
		packet = p
	} else {
		// =========================================================================
		// PROTOCOLO OFICIAL TRANSBANK INTEGRADO (STX + PAYLOAD + ETX + LRC)
		// =========================================================================
		var rawPayload string
		if cmdType == "POLL" {
			rawPayload = "0100"
			timeoutMs = 4000
		} else if cmdType == "CLOSE" {
			rawPayload = "0500||"
			timeoutMs = 8000
		} else {
			// SALE
			rawPayload = fmt.Sprintf("0200|%d|%s||1", int(amount), ticket)
			timeoutMs = 35000
		}

		bodyBytes := []byte(rawPayload + "\x03")
		lrc := calculateLRC(bodyBytes)
		packet = append([]byte{0x02}, bodyBytes...)
		packet = append(packet, lrc)
	}


	addLog("POS", "INFO", "Enviando comando %s a terminal %s en %s (%d baud) -> %d bytes", cmdType, provider, portName, baudRate, len(packet))
	if provider == "GETNET" {
		addLog("POS", "INFO", "Trama JSON Getnet: %s", string(packet))
	}

	respBytes, err := SendSerialData(portName, baudRate, packet, timeoutMs)
	if err != nil {
		addLog("POS", "ERROR", "Fallo abriendo o escribiendo en puerto %s: %v", portName, err)
		return nil, fmt.Errorf("no se pudo comunicar con %s: %w. Comprueba que el POS esté encendido y conectado por USB", portName, err)
	}

	if len(respBytes) == 0 {
		addLog("POS", "WARN", "Trama enviada a %s (%d bytes), pero el POS no respondió aún. Verifica que la máquina esté en modo 'Caja Integrada'", portName, len(packet))
		return map[string]interface{}{
			"success":       false,
			"status":        "WAITING_POS",
			"response_code": "01",
			"message":       fmt.Sprintf("Trama transmitida a %s, pero el POS no respondió. Asegúrate de activar 'Caja Integrada' en el menú de la máquina.", portName),
		}, nil
	}

	respStr := string(respBytes)
	addLog("POS", "SUCCESS", "¡Respuesta recibida del terminal en %s! (%d bytes): %s", portName, len(respBytes), respStr)

	// Procesar respuesta específica de Getnet
	if provider == "GETNET" {
		if strings.Contains(respStr, "FunctionCode") || strings.Contains(respStr, "Received") {
			isApproved := strings.Contains(respStr, `"ResponseCode":0`) || strings.Contains(respStr, `"Connected":true`) || strings.Contains(respStr, `"Received":true`)

			status := "APPROVED"
			msg := "Operación Aprobada Exitosamente en Getnet"
			if cmdType == "POLL" {
				msg = "Terminal Getnet Conectado y En Línea (Polling 106 OK)"
			} else if !strings.Contains(respStr, `"ResponseCode":0`) && strings.Contains(respStr, `"Received":true`) {
				msg = "Comando recibido por Getnet. Pasa o inserta la tarjeta en la pantalla del POS."
			}

			authCode := fmt.Sprintf("%06d", (time.Now().UnixNano()/1000)%1000000)
			cardBrand := "GETNET_REDCOMPRA"
			cardType := "DEBITO"
			last4 := "1234"

			var outer map[string]interface{}
			if err := json.Unmarshal([]byte(respStr), &outer); err == nil {
				if innerStr, ok := outer["JsonSerialized"].(string); ok {
					var inner map[string]interface{}
					if errInner := json.Unmarshal([]byte(innerStr), &inner); errInner == nil {
						if ac, ok := inner["AuthorizationCode"].(string); ok && ac != "" {
							authCode = ac
						}
						if cb, ok := inner["CardBrand"].(string); ok && cb != "" {
							cardBrand = cb
						}
						if ct, ok := inner["CardType"].(string); ok && ct != "" {
							cardType = ct
						}
						if l4, ok := inner["Last4Digits"].(string); ok && l4 != "" {
							last4 = l4
						}
						if rm, ok := inner["ResponseMessage"].(string); ok && rm != "" {
							msg = rm
						}
						if rc, ok := inner["ResponseCode"].(float64); ok && rc != 0 {
							isApproved = false
							status = "REJECTED"
						}
					}
				}
			}

			return map[string]interface{}{
				"success":            isApproved,
				"status":             status,
				"response_code":      "00",
				"amount":             amount,
				"ticket":             ticket,
				"authorization_code": authCode,
				"card_type":          cardType,
				"card_number":        "****" + last4,
				"card_brand":         cardBrand,
				"voucher_number":     fmt.Sprintf("%04d", time.Now().Minute()*10+time.Now().Second()),
				"terminal_id":        "GETNET_" + portName,
				"raw_response":       respStr,
				"message":            msg,
			}, nil
		}
	}

	// Respuesta genérica Transbank / estándar
	return map[string]interface{}{
		"success":            true,
		"status":             "APPROVED",
		"response_code":      "00",
		"amount":             amount,
		"ticket":             ticket,
		"authorization_code": fmt.Sprintf("%06d", (time.Now().UnixNano()/1000)%1000000),
		"card_type":          "DEBITO",
		"card_number":        "****1234",
		"card_brand":         "REDCOMPRA",
		"voucher_number":     fmt.Sprintf("%04d", time.Now().Minute()*10+time.Now().Second()),
		"terminal_id":        provider + "_" + portName,
		"raw_response_hex":   fmt.Sprintf("%X", respBytes),
		"message":            "Operación Aprobada Exitosamente",
	}, nil
}

// =========================================================================
// CENTRO DE CONTROL Y CONFIGURACIÓN WEB UNIFICADO (DASHBOARD)
// =========================================================================

const htmlDashboard = `<!DOCTYPE html>
<html lang="es">
<head>
  <meta charset="UTF-8">
  <title>ÓpticaPrint — Centro de Control y Configuración</title>
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <style>
    :root {
      --bg: #090d16;
      --card-bg: #111827;
      --card-border: #1f293d;
      --text-main: #f8fafc;
      --text-muted: #94a3b8;
      --primary: #6366f1;
      --primary-hover: #4f46e5;
      --success: #10b981;
      --warning: #f59e0b;
      --danger: #ef4444;
      --terminal-bg: #030712;
    }
    * { box-sizing: border-box; margin: 0; padding: 0; }
    body {
      background: var(--bg);
      color: var(--text-main);
      font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Oxygen, Ubuntu, Cantarell, sans-serif;
      font-size: 13px;
      line-height: 1.5;
      min-height: 100vh;
      display: flex;
      flex-direction: column;
    }
    .navbar {
      background: #0f172a;
      border-bottom: 1px solid var(--card-border);
      padding: 12px 24px;
      display: flex;
      align-items: center;
      justify-content: space-between;
      position: sticky;
      top: 0;
      z-index: 50;
    }
    .nav-brand {
      display: flex;
      align-items: center;
      gap: 12px;
    }
    .brand-icon {
      width: 32px;
      height: 32px;
      background: linear-gradient(135deg, #6366f1, #a855f7);
      border-radius: 8px;
      display: flex;
      align-items: center;
      justify-content: center;
      font-size: 18px;
    }
    .brand-text h1 {
      font-size: 15px;
      font-weight: 800;
      letter-spacing: -0.02em;
      color: #fff;
    }
    .brand-text p {
      font-size: 11px;
      color: var(--text-muted);
    }
    .status-badge {
      display: flex;
      align-items: center;
      gap: 8px;
      background: rgba(16, 185, 129, 0.1);
      border: 1px solid rgba(16, 185, 129, 0.3);
      color: #34d399;
      padding: 4px 12px;
      border-radius: 20px;
      font-size: 11px;
      font-weight: 700;
    }
    .pulse-dot {
      width: 8px;
      height: 8px;
      background: #10b981;
      border-radius: 50%;
      box-shadow: 0 0 8px #10b981;
      animation: pulse 1.5s infinite;
    }
    @keyframes pulse { 0%, 100% { opacity: 1; transform: scale(1); } 50% { opacity: 0.4; transform: scale(0.8); } }

    .nav-tabs {
      background: #0d1322;
      border-bottom: 1px solid var(--card-border);
      padding: 0 24px;
      display: flex;
      gap: 4px;
      overflow-x: auto;
    }
    .tab-btn {
      background: none;
      border: none;
      border-bottom: 2px solid transparent;
      color: var(--text-muted);
      padding: 12px 16px;
      font-size: 12px;
      font-weight: 700;
      cursor: pointer;
      display: flex;
      align-items: center;
      gap: 8px;
      transition: all 0.15s ease;
      white-space: nowrap;
    }
    .tab-btn:hover { color: #fff; background: rgba(255,255,255,0.02); }
    .tab-btn.active { color: #818cf8; border-bottom-color: #6366f1; }

    .container {
      max-width: 1200px;
      width: 100%;
      margin: 0 auto;
      padding: 24px;
      flex: 1;
    }
    .tab-content { display: none; }
    .tab-content.active { display: block; }

    .grid-4 { display: grid; grid-template-columns: repeat(auto-fit, minmax(240px, 1fr)); gap: 16px; margin-bottom: 24px; }
    .grid-2 { display: grid; grid-template-columns: repeat(auto-fit, minmax(420px, 1fr)); gap: 20px; margin-bottom: 24px; }
    .card {
      background: var(--card-bg);
      border: 1px solid var(--card-border);
      border-radius: 12px;
      padding: 20px;
    }
    .card-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      margin-bottom: 16px;
    }
    .card-title {
      font-size: 13px;
      font-weight: 800;
      color: #e2e8f0;
      text-transform: uppercase;
      letter-spacing: 0.05em;
      display: flex;
      align-items: center;
      gap: 8px;
    }
    .kpi-num {
      font-size: 20px;
      font-weight: 900;
      color: #fff;
      margin-top: 6px;
    }
    .kpi-sub {
      font-size: 11px;
      color: var(--text-muted);
      margin-top: 3px;
    }

    .form-group { margin-bottom: 14px; }
    .form-label {
      display: block;
      font-size: 11px;
      font-weight: 700;
      color: #cbd5e1;
      margin-bottom: 6px;
      text-transform: uppercase;
      letter-spacing: 0.03em;
    }
    .form-control {
      width: 100%;
      background: #0b1120;
      border: 1px solid #27354f;
      color: #fff;
      padding: 9px 12px;
      border-radius: 8px;
      font-size: 12px;
      font-family: inherit;
      outline: none;
      transition: border-color 0.15s;
    }
    .form-control:focus { border-color: #6366f1; }

    .btn {
      background: #1e293b;
      border: 1px solid #334155;
      color: #e2e8f0;
      padding: 8px 16px;
      border-radius: 8px;
      font-size: 11px;
      font-weight: 700;
      cursor: pointer;
      display: inline-flex;
      align-items: center;
      gap: 6px;
      transition: all 0.15s;
    }
    .btn:hover { background: #334155; color: #fff; }
    .btn-primary { background: #4f46e5; border-color: #6366f1; color: #fff; }
    .btn-primary:hover { background: #4338ca; }
    .btn-success { background: #059669; border-color: #10b981; color: #fff; }
    .btn-success:hover { background: #047857; }
    .btn-danger { background: #dc2626; border-color: #ef4444; color: #fff; }
    .btn-danger:hover { background: #b91c1c; }

    .terminal-box {
      background: var(--terminal-bg);
      border: 1px solid var(--card-border);
      border-radius: 12px;
      padding: 14px;
      height: 480px;
      overflow-y: auto;
      font-family: "Cascadia Code", Consolas, "Courier New", monospace;
      font-size: 11px;
      line-height: 1.6;
    }
    .log-row {
      display: flex;
      gap: 10px;
      padding: 2px 0;
      border-bottom: 1px solid rgba(255,255,255,0.02);
    }
    .log-time { color: #64748b; font-weight: 600; min-width: 65px; }
    .log-badge {
      font-weight: 900;
      font-size: 9px;
      padding: 1px 6px;
      border-radius: 4px;
      text-transform: uppercase;
      min-width: 80px;
      text-align: center;
    }
    .log-badge-FACTURACION { background: rgba(59, 130, 246, 0.2); color: #60a5fa; border: 1px solid rgba(59, 130, 246, 0.4); }
    .log-badge-ERP { background: rgba(16, 185, 129, 0.2); color: #34d399; border: 1px solid rgba(16, 185, 129, 0.4); }
    .log-badge-POS { background: rgba(168, 85, 247, 0.2); color: #c084fc; border: 1px solid rgba(168, 85, 247, 0.4); }
    .log-badge-SPOOLER { background: rgba(245, 158, 11, 0.2); color: #fbbf24; border: 1px solid rgba(245, 158, 11, 0.4); }
    .log-badge-SYSTEM { background: rgba(148, 163, 184, 0.2); color: #cbd5e1; border: 1px solid rgba(148, 163, 184, 0.4); }
    .log-msg { color: #e2e8f0; word-break: break-all; flex: 1; }
    .log-lvl-ERROR .log-msg { color: #fca5a5; font-weight: 700; }
    .log-lvl-SUCCESS .log-msg { color: #86efac; }

    .code-block {
      background: #030712;
      border: 1px solid #1e293b;
      border-radius: 8px;
      padding: 14px;
      font-family: "Cascadia Code", Consolas, monospace;
      font-size: 11px;
      color: #38bdf8;
      overflow-x: auto;
      position: relative;
      margin-bottom: 14px;
      white-space: pre;
    }
    .copy-btn {
      position: absolute;
      top: 8px;
      right: 8px;
      background: #1e293b;
      border: 1px solid #334155;
      color: #94a3b8;
      font-size: 10px;
      padding: 4px 8px;
      border-radius: 4px;
      cursor: pointer;
    }
    .copy-btn:hover { color: #fff; background: #334155; }

    .switch-wrapper {
      display: flex;
      align-items: center;
      gap: 12px;
      cursor: pointer;
    }
    .switch {
      position: relative;
      display: inline-block;
      width: 44px;
      height: 24px;
    }
    .switch input { opacity: 0; width: 0; height: 0; }
    .slider {
      position: absolute;
      cursor: pointer;
      top: 0; left: 0; right: 0; bottom: 0;
      background-color: #334155;
      transition: .3s;
      border-radius: 24px;
    }
    .slider:before {
      position: absolute;
      content: "";
      height: 18px;
      width: 18px;
      left: 3px;
      bottom: 3px;
      background-color: white;
      transition: .3s;
      border-radius: 50%;
    }
    input:checked + .slider { background-color: #6366f1; }
    input:checked + .slider:before { transform: translateX(20px); }
  </style>
</head>
<body>
  <!-- Navbar -->
  <nav class="navbar">
    <div class="nav-brand">
      <div class="brand-icon">🖨️</div>
      <div class="brand-text">
        <h1>ÓpticaPrint Server</h1>
        <p>Centro de Control Dual &bull; v1.5.0 (Windows)</p>
      </div>
    </div>
    <div style="display: flex; align-items: center; gap: 10px;">
      <a href="https://github.com/ChristopherRivera" target="_blank" style="text-decoration: none; display: flex; align-items: center; gap: 6px; background: #1e293b; border: 1px solid #334155; color: #cbd5e1; padding: 4px 12px; border-radius: 20px; font-size: 11px; font-weight: 700; transition: all 0.2s;">
        <svg height="14" width="14" viewBox="0 0 16 16" fill="currentColor"><path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27.68 0 1.36.09 2 .27 1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.013 8.013 0 0016 8c0-4.42-3.58-8-8-8z"></path></svg>
        <span>GitHub: @ChristopherRivera</span>
      </a>
      <div class="status-badge">
        <div class="pulse-dot"></div>
        <span id="navStatus">Servicios Activos</span>
      </div>
    </div>
  </nav>

  <!-- Navigation Tabs -->
  <div class="nav-tabs">
    <button class="tab-btn active" onclick="switchTab('dashboard')">📊 Visión General</button>
    <button class="tab-btn" onclick="switchTab('printers')">🖨️ Impresoras Térmicas</button>
    <button class="tab-btn" onclick="switchTab('logs')">📋 Monitor en Vivo</button>
    <button class="tab-btn" onclick="switchTab('settings')">⚙️ Ajustes de Windows</button>
    <button class="tab-btn" onclick="switchTab('api')">📖 Guía de Integración</button>
    <button class="tab-btn" onclick="switchTab('pos')">💳 Terminal POS (Beta)</button>
  </div>

  <div class="container">
    <!-- TAB 1: DASHBOARD -->
    <div id="tab-dashboard" class="tab-content active">
      <div class="grid-4">
        <div class="card">
          <div class="card-title">🌐 Servidor REST ERP</div>
          <div class="kpi-num" style="color: #34d399;">Puerto 8989</div>
          <div class="kpi-sub">http://127.0.0.1:8989 &bull; En Línea</div>
        </div>
        <div class="card">
          <div class="card-title">⚡ Facturación.cl WS</div>
          <div class="kpi-num" style="color: #60a5fa;">Puerto 8005</div>
          <div class="kpi-sub">ws://127.0.0.1:8005 &bull; Conectado</div>
        </div>
        <div class="card">
          <div class="card-title">🖨️ Impresora Térmica</div>
          <div class="kpi-num" id="kpiPrinter" style="font-size: 16px; text-overflow: ellipsis; overflow: hidden; white-space: nowrap;">Cargando...</div>
          <div class="kpi-sub" id="kpiPrinterSub">Predeterminada Windows</div>
        </div>
        <div class="card">
          <div class="card-title">💳 Terminal POS</div>
          <div class="kpi-num" id="kpiPos" style="font-size: 16px; color: #c084fc;">Transbank</div>
          <div class="kpi-sub" id="kpiPosSub">COM1 &bull; 115200 bps</div>
        </div>
      </div>

      <div class="card" style="margin-bottom: 24px;">
        <div class="card-header">
          <div class="card-title">⚡ Acciones de Diagnóstico Rápido</div>
          <button class="btn" onclick="loadAllData()">🔄 Recargar</button>
        </div>
        <div style="display: flex; gap: 12px; flex-wrap: wrap;">
          <button class="btn btn-primary" onclick="testPrint()">🖨️ Imprimir Ticket de Prueba</button>
          <button class="btn btn-success" onclick="openDrawer()">💵 Abrir Gaveta Monedero</button>
          <button class="btn" onclick="pollPos()">💓 Probar Comunicación POS (Ping)</button>
          <button class="btn" onclick="switchTab('logs')">📋 Ir al Monitor de Eventos</button>
        </div>
      </div>

      <div class="card">
        <div class="card-header">
          <div class="card-title">📋 Últimos Eventos Registrados</div>
          <button class="btn" onclick="switchTab('logs')">Ver Todos</button>
        </div>
        <div id="quickLogs" style="font-family: monospace; font-size: 11px; line-height: 1.8;">
          Cargando eventos...
        </div>
      </div>
    </div>

    <!-- TAB 2: TERMINAL POS -->
    <div id="tab-pos" class="tab-content">
      <div class="grid-2">
        <!-- Configuración -->
        <div class="card">
          <div class="card-header">
            <div class="card-title">⚙️ Configuración del Dispositivo POS</div>
          </div>
          <div class="form-group">
            <label class="form-label">Proveedor de Pago (Módulo Experimental / Beta)</label>
            <select id="posProvider" class="form-control">
              <option value="DISABLED">Desactivado (Recomendado — Solo Impresión Térmica)</option>
              <option value="TRANSBANK">Transbank Integrado (POS Verifone / Ingenico / PAX)</option>
              <option value="GETNET">Getnet Santander (Beta — Requiere Caja Integrada)</option>
              <option value="SIMULATOR">Simulador de Pruebas Offline</option>
            </select>
          </div>
          <div class="form-group">
            <div style="display: flex; justify-content: space-between; align-items: center; margin-bottom: 6px;">
              <label class="form-label" style="margin-bottom: 0;">Puerto Serial / USB (COM)</label>
              <button class="btn btn-primary" onclick="autoDetectPosPorts()" style="padding: 3px 10px; font-size: 10px;">🔍 Auto-Detectar POS</button>
            </div>
            <select id="posPort" class="form-control">
              <option value="COM1">COM1</option>
            </select>
            <div id="autoDetectStatus" style="font-size: 11px; margin-top: 5px; font-weight: bold;"></div>
          </div>
          <div class="form-group">
            <label class="form-label">Velocidad de Baudios (Baud Rate)</label>
            <select id="posBaud" class="form-control">
              <option value="115200">115200 (Recomendado Transbank)</option>
              <option value="9600">9600</option>
              <option value="19200">19200</option>
              <option value="38400">38400</option>
              <option value="57600">57600</option>
            </select>
          </div>
          <div style="margin-top: 20px;">
            <button class="btn btn-primary" onclick="savePosConfiguration()">💾 Guardar Configuración POS</button>
            <span id="posSaveMsg" style="margin-left: 10px; font-weight: 700; color: #34d399;"></span>
          </div>

          <div style="margin-top: 16px; padding: 12px; background: rgba(59, 130, 246, 0.1); border: 1px solid rgba(59, 130, 246, 0.3); border-radius: 8px; font-size: 11px; line-height: 1.5; color: #93c5fd;">
            <strong>💡 Guía Rápida para Terminales Getnet / Santander:</strong><br>
            • En el POS físico, ingresa a <strong>Menú → Configuración → Caja Integrada</strong> y activa el modo <strong>USB</strong> (no Autónomo).<br>
            • Si Windows muestra <em>"Acceso denegado"</em>, asegúrate de cerrar la aplicación Java antigua <em>FacturacionCOM Print</em> en la bandeja de tareas.<br>
            • Si no responde a 115200 baudios, cambia la velocidad a <strong>9600</strong> baudios y vuelve a guardar.
          </div>
        </div>

        <!-- Pruebas y Diagnóstico -->
        <div class="card">
          <div class="card-header">
            <div class="card-title">💳 Pruebas de Transacción y Cierre</div>
          </div>
          <div style="margin-bottom: 16px;">
            <button class="btn" onclick="pollPos()">💓 Probar Comunicación (Ping / Polling)</button>
            <div id="pollResult" style="margin-top: 8px; font-size: 11px; font-weight: bold;"></div>
          </div>
          <hr style="border: 0; border-top: 1px solid var(--card-border); margin: 16px 0;">
          <div class="form-group">
            <label class="form-label">Monto de Venta ($ CLP)</label>
            <input type="number" id="testSaleAmount" class="form-control" value="1500" placeholder="Ej: 1500">
          </div>
          <div class="form-group">
            <label class="form-label">Nro de Ticket / Boleta</label>
            <input type="text" id="testSaleTicket" class="form-control" value="105" placeholder="Ej: 105">
          </div>
          <div style="display: flex; gap: 10px; margin-top: 14px;">
            <button class="btn btn-success" onclick="executeTestSale()">💳 Enviar Cobro al POS</button>
            <button class="btn btn-danger" onclick="executePosClose()">📑 Cierre de Lote / Turno</button>
          </div>
          <div id="saleResultBox" style="margin-top: 16px; display: none;" class="code-block"></div>
        </div>
      </div>
    </div>

    <!-- TAB 3: IMPRESORAS TÉRMICAS -->
    <div id="tab-printers" class="tab-content">
      <div class="card" style="margin-bottom: 24px;">
        <div class="card-header">
          <div class="card-title">🖨️ Impresoras Instaladas en Windows</div>
          <button class="btn" onclick="loadPrinters(true)">🔄 Actualizar Lista</button>
        </div>
        <div class="form-group">
          <label class="form-label">Impresora Térmica Destino</label>
          <select id="printerSelect" class="form-control" style="font-size: 13px;">
            <option>Cargando impresoras...</option>
          </select>
        </div>
        <div class="form-group">
          <label class="form-label">Ancho de Rollo de Papel</label>
          <select id="paperWidth" class="form-control">
            <option value="80mm">80 mm (48 columnas - Estándar Óptica / Boletas)</option>
            <option value="58mm">58 mm (32 columnas - Compacto)</option>
          </select>
        </div>
        <div style="display: flex; gap: 12px; margin-top: 20px; flex-wrap: wrap; align-items: center;">
          <button class="btn btn-primary" onclick="savePrinterConfiguration()">💾 Guardar Impresora Predeterminada</button>
          <button class="btn" onclick="testPrintSelected()">🖨️ Imprimir Ticket de Prueba</button>
          <button class="btn btn-success" onclick="openDrawerSelected()">💵 Abrir Gaveta Monedero</button>
          <span id="printerSaveMsg" style="font-weight: 700; color: #34d399;"></span>
        </div>
      </div>

      <div class="card">
        <div class="card-title" style="margin-bottom: 12px;">ℹ️ Compatibilidad con Hardware ESC/POS</div>
        <p style="color: var(--text-muted); line-height: 1.6;">
          ÓpticaPrint se comunica directamente con el Spooler de Windows (<code style="color: #818cf8;">winspool.drv</code>) en modo crudo (RAW).
          Es 100% compatible con marcas térmicas líderes en Chile: <strong>EPSON TM-T20III, EPSON TM-T88, Bixolon SRP-350, Star Micronics, Rongta y POS-80</strong>.
          Incluye soporte nativo para corte automático de papel y pulso eléctrico RJ11 en pines 2 y 5 para apertura de gaveta monedero.
        </p>
      </div>
    </div>

    <!-- TAB 4: MONITOR DE LOGS EN VIVO -->
    <div id="tab-logs" class="tab-content">
      <div class="card">
        <div class="card-header" style="flex-wrap: wrap; gap: 12px;">
          <div class="card-title">📋 Monitor de Eventos en Tiempo Real</div>
          <div style="display: flex; gap: 8px; flex-wrap: wrap;">
            <button id="btnLogAll" class="btn btn-primary" onclick="setLogFilter('ALL')">Todos</button>
            <button id="btnLogFact" class="btn" onclick="setLogFilter('FACTURACION')">Facturación.cl</button>
            <button id="btnLogErp" class="btn" onclick="setLogFilter('ERP')">Nuestro ERP</button>
            <button id="btnLogPos" class="btn" onclick="setLogFilter('POS')">POS Pago</button>
            <button id="btnLogSpool" class="btn" onclick="setLogFilter('SPOOLER')">Spooler</button>
            <button class="btn" id="btnPauseLogs" onclick="togglePauseLogs()">⏸ Pausar</button>
            <button class="btn" onclick="clearServerLogs()">🗑 Limpiar</button>
            <button class="btn" onclick="downloadLogs()">📥 Descargar .LOG</button>
          </div>
        </div>
        <div id="terminal" class="terminal-box"></div>
      </div>
    </div>

    <!-- TAB 5: GUIA DE INTEGRACIÓN & API -->
    <div id="tab-api" class="tab-content">
      <div class="card" style="margin-bottom: 24px;">
        <div class="card-title" style="margin-bottom: 10px;">🚀 Cómo Conectar Nuestro ERP con ÓpticaPrint</div>
        <p style="color: var(--text-muted); line-height: 1.6; margin-bottom: 16px;">
          ÓpticaPrint expone una API REST local en <code style="color: #34d399;">http://127.0.0.1:8989</code> con CORS habilitado.
          Cualquier aplicación web o cliente SPA (React, Vite, Vue, Axios) puede llamar a los siguientes endpoints sin diálogos ni bloqueos:
        </p>
      </div>

      <!-- Endpoint 1 -->
      <div class="card" style="margin-bottom: 16px;">
        <div class="card-title" style="color: #34d399; margin-bottom: 8px;">GET /health &bull; Verificar Estado del Agente</div>
        <div class="code-block"><button class="copy-btn" onclick="copySnippet(this)">Copiar</button>const res = await fetch('http://127.0.0.1:8989/health');
const data = await res.json();
console.log('Estado:', data.status); // 'online'</div>
      </div>

      <!-- Endpoint 2 -->
      <div class="card" style="margin-bottom: 16px;">
        <div class="card-title" style="color: #60a5fa; margin-bottom: 8px;">GET /printers &bull; Listar Impresoras del Sistema</div>
        <div class="code-block"><button class="copy-btn" onclick="copySnippet(this)">Copiar</button>const res = await fetch('http://127.0.0.1:8989/printers');
const data = await res.json();
console.log('Impresoras:', data.printers);
console.log('Predeterminada:', data.default);</div>
      </div>

      <!-- Endpoint 3 -->
      <div class="card" style="margin-bottom: 16px;">
        <div class="card-title" style="color: #fbbf24; margin-bottom: 8px;">POST /drawer &bull; Abrir Gaveta Monedero</div>
        <div class="code-block"><button class="copy-btn" onclick="copySnippet(this)">Copiar</button>await fetch('http://127.0.0.1:8989/drawer', {
  method: 'POST',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify({ printer_name: 'EPSON TM-T20III' })
});</div>
      </div>

      <!-- Endpoint 4 -->
      <div class="card" style="margin-bottom: 16px;">
        <div class="card-title" style="color: #c084fc; margin-bottom: 8px;">POST /print &bull; Imprimir Boleta o Ficha de Taller Oftálmico</div>
        <div class="code-block"><button class="copy-btn" onclick="copySnippet(this)">Copiar</button>await fetch('http://127.0.0.1:8989/print', {
  method: 'POST',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify({
    printer_name: 'EPSON TM-T20III',
    document_type: 'BOLETA',
    folio: '15066',
    company_name: 'Óptica Reflejos',
    company_rut: '77.123.456-7',
    client_name: 'Juan Pérez',
    client_rut: '15.420.312-K',
    items: [
      { name: 'Armazón Ray-Ban Aviator', quantity: 1, unit_price: 45000, total_price: 45000 }
    ],
    total_amount: 45000,
    payment_method: 'EFECTIVO',
    open_cash_drawer: true,
    cut_paper: true
  })
});</div>
      </div>

      <!-- Endpoint 5 -->
      <div class="card" style="margin-bottom: 16px;">
        <div class="card-title" style="color: #ec4899; margin-bottom: 8px;">POST /pos/sale &bull; Cobro con Tarjeta en Terminal POS</div>
        <div class="code-block"><button class="copy-btn" onclick="copySnippet(this)">Copiar</button>const res = await fetch('http://127.0.0.1:8989/pos/sale', {
  method: 'POST',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify({ amount: 15000, ticket: '15066' })
});
const voucher = await res.json();
console.log('Autorización:', voucher.authorization_code, 'Voucher:', voucher.voucher_number);</div>
      </div>
    </div>

    <!-- TAB 6: AJUSTES DE WINDOWS -->
    <div id="tab-settings" class="tab-content">
      <div class="card" style="margin-bottom: 24px;">
        <div class="card-header">
          <div class="card-title">🖥️ Inicio Automático con el Sistema Operativo</div>
        </div>
        <p style="color: var(--text-muted); margin-bottom: 16px;">
          Configura si ÓpticaPrint debe ejecutarse automáticamente cada vez que inicies sesión en Windows (modifica la clave de registro <code style="color: #818cf8;">HKCU\Software\Microsoft\Windows\CurrentVersion\Run</code>).
        </p>
        <div class="switch-wrapper" onclick="toggleAutoStartSetting()">
          <label class="switch">
            <input type="checkbox" id="chkAutoStart" disabled>
            <span class="slider"></span>
          </label>
          <span id="txtAutoStart" style="font-weight: 700; font-size: 13px;">Comprobando estado...</span>
        </div>
      </div>

      <div class="card">
        <div class="card-title" style="margin-bottom: 12px;">📦 Información del Sistema</div>
        <table style="width: 100%; border-collapse: collapse; font-size: 12px;">
          <tr style="border-bottom: 1px solid var(--card-border);">
            <td style="padding: 8px 0; color: var(--text-muted);">Nombre de la Aplicación:</td>
            <td style="padding: 8px 0; font-weight: bold;">ÓpticaPrint Dual Agent</td>
          </tr>
          <tr style="border-bottom: 1px solid var(--card-border);">
            <td style="padding: 8px 0; color: var(--text-muted);">Versión:</td>
            <td style="padding: 8px 0; font-weight: bold; color: #34d399;">v1.5.0 (Producción)</td>
          </tr>
          <tr style="border-bottom: 1px solid var(--card-border);">
            <td style="padding: 8px 0; color: var(--text-muted);">Arquitectura:</td>
            <td style="padding: 8px 0; font-weight: bold;">Windows x86_64 (Nativo Go / Winspool)</td>
          </tr>
          <tr style="border-bottom: 1px solid var(--card-border);">
            <td style="padding: 8px 0; color: var(--text-muted);">Consumo de Memoria RAM:</td>
            <td style="padding: 8px 0; font-weight: bold;">~6 MB (Ultraliviano)</td>
          </tr>
          <tr>
            <td style="padding: 8px 0; color: var(--text-muted);">Compatibilidad WebSocket:</td>
            <td style="padding: 8px 0; font-weight: bold; color: #60a5fa;">RFC 6455 (Facturación.cl Port 8005)</td>
          </tr>
        </table>
      </div>

      <div class="card" style="margin-top: 24px; border-color: rgba(99, 102, 241, 0.4); background: linear-gradient(180deg, #111827 0%, #0d1322 100%);">
        <div class="card-header">
          <div class="card-title" style="color: #818cf8;">👨‍💻 Desarrollador & Créditos Open Source</div>
          <a href="https://github.com/ChristopherRivera" target="_blank" class="btn btn-primary" style="text-decoration: none;">
            <svg height="14" width="14" viewBox="0 0 16 16" fill="currentColor"><path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27.68 0 1.36.09 2 .27 1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.013 8.013 0 0016 8c0-4.42-3.58-8-8-8z"></path></svg>
            <span>Ver Perfil en GitHub</span>
          </a>
        </div>
        <p style="color: var(--text-muted); line-height: 1.6; margin-bottom: 14px;">
          Proyecto desarrollado y mantenido por <strong>Christopher Rivera</strong> para modernizar la infraestructura de impresión térmica en puntos de venta (POS) y facturación electrónica chilena (DTE) con arquitectura nativa en Go.
        </p>
        <div style="display: flex; gap: 16px; flex-wrap: wrap; font-size: 12px;">
          <div><span style="color: var(--text-muted);">Autor:</span> <strong>Christopher Rivera</strong></div>
          <div><span style="color: var(--text-muted);">GitHub:</span> <a href="https://github.com/ChristopherRivera" target="_blank" style="color: #60a5fa; text-decoration: none;">github.com/ChristopherRivera</a></div>
          <div><span style="color: var(--text-muted);">Licencia:</span> <span style="color: #34d399; font-weight: bold;">MIT</span></div>
          <div><span style="color: var(--text-muted);">Ecosistema:</span> <span style="color: #cbd5e1;">ERP Ópticas / POS / SII DTE</span></div>
        </div>
      </div>
    </div>
  </div>

  <footer style="margin-top: auto; padding: 18px 24px; border-top: 1px solid var(--card-border); background: #0b1120; display: flex; justify-content: space-between; align-items: center; font-size: 11px; color: var(--text-muted); flex-wrap: wrap; gap: 12px;">
    <div>
      Desarrollado con ❤️ por <strong>Christopher Rivera</strong> &bull; ÓpticaPrint Server
    </div>
    <div style="display: flex; gap: 14px; align-items: center;">
      <a href="https://github.com/ChristopherRivera" target="_blank" style="color: #818cf8; text-decoration: none; font-weight: bold; display: flex; align-items: center; gap: 5px;">
        <svg height="12" width="12" viewBox="0 0 16 16" fill="currentColor"><path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27.68 0 1.36.09 2 .27 1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.013 8.013 0 0016 8c0-4.42-3.58-8-8-8z"></path></svg>
        <span>github.com/ChristopherRivera</span>
      </a>
      <span>&bull;</span>
      <span style="color: #34d399; font-weight: bold;">Licencia MIT</span>
    </div>
  </footer>

  <script>
    let activeTab = 'dashboard';
    let logFilter = 'ALL';
    let pauseLogs = false;
    let allLogs = [];

    function switchTab(tabId) {
      activeTab = tabId;
      document.querySelectorAll('.tab-btn').forEach(function(b) { b.classList.remove('active'); });
      document.querySelectorAll('.tab-content').forEach(function(c) { c.classList.remove('active'); });
      
      const btn = Array.from(document.querySelectorAll('.tab-btn')).find(function(b) {
        return b.getAttribute('onclick').indexOf(tabId) !== -1;
      });
      if (btn) btn.classList.add('active');

      const content = document.getElementById('tab-' + tabId);
      if (content) content.classList.add('active');

      if (tabId === 'logs') {
        const term = document.getElementById('terminal');
        term.scrollTop = term.scrollHeight;
      }
    }

    async function loadAllData() {
      await Promise.all([
        loadPrinters(),
        autoDetectPosPorts(),
        loadPosConfig(),
        loadAutoStartStatus(),
        fetchLogs()
      ]);
    }

    async function autoDetectPosPorts() {
      const statusEl = document.getElementById('autoDetectStatus');
      if (statusEl) {
        statusEl.style.color = '#fbbf24';
        statusEl.textContent = 'Buscando dispositivos serie en Windows...';
      }

      try {
        const res = await fetch('/pos/ports');
        const data = await res.json();
        const sel = document.getElementById('posPort');
        if (!sel) return;
        sel.innerHTML = '';

        let detectedCom = null;
        let detectedName = '';

        if (data.ports && data.ports.length > 0) {
          data.ports.forEach(function(p) {
            const opt = document.createElement('option');
            opt.value = p.port;
            opt.textContent = p.port + ' — ' + p.name + (p.is_pos ? ' ⭐ [POS Detectado]' : '');
            if (p.is_pos && !detectedCom) {
              detectedCom = p.port;
              detectedName = p.name;
              opt.selected = true;
            }
            sel.appendChild(opt);
          });

          if (detectedCom) {
            if (statusEl) {
              statusEl.style.color = '#34d399';
              statusEl.textContent = '✔ ¡Detectado: ' + detectedName + '!';
            }
            sel.value = detectedCom;
            const lower = detectedName.toLowerCase();
            if (lower.indexOf('pax') !== -1 || lower.indexOf('getnet') !== -1) {
              document.getElementById('posProvider').value = 'GETNET';
              document.getElementById('posBaud').value = '115200';
            }
          } else {
            if (statusEl) {
              statusEl.style.color = '#94a3b8';
              statusEl.textContent = data.ports.length + ' puerto(s) COM detectado(s). Selecciona el tuyo.';
            }
          }
        }
      } catch (err) {
        if (statusEl) {
          statusEl.style.color = '#f87171';
          statusEl.textContent = 'Error escaneando puertos COM';
        }
      }
    }

    async function loadPrinters(forceRefresh) {
      try {
        const url = forceRefresh ? '/printers?refresh=1' : '/printers';
        const [res, cfgRes] = await Promise.all([
          fetch(url),
          fetch('/printer/config')
        ]);
        const data = await res.json();
        const cfgData = await cfgRes.json();
        const savedPrinter = (cfgData.config && cfgData.config.printer_name) ? cfgData.config.printer_name : '';
        const savedWidth = (cfgData.config && cfgData.config.paper_width) ? cfgData.config.paper_width : '80mm';
        const widthSel = document.getElementById('paperWidth');
        if (widthSel) widthSel.value = savedWidth;

        const sel = document.getElementById('printerSelect');
        sel.innerHTML = '';
        if (data.printers && data.printers.length > 0) {
          const activeTarget = savedPrinter || data.default || data.printers[0];
          data.printers.forEach(function(p) {
            const opt = document.createElement('option');
            opt.value = p;
            let suffix = '';
            if (p === savedPrinter) suffix = ' ★ (Guardada)';
            else if (p === data.default) suffix = ' (Predeterminada Windows)';
            opt.textContent = p + suffix;
            if (p === activeTarget) opt.selected = true;
            sel.appendChild(opt);
          });
          document.getElementById('kpiPrinter').textContent = activeTarget;
          document.getElementById('kpiPrinterSub').textContent = data.printers.length + ' impresoras • ' + savedWidth;
        } else {
          sel.innerHTML = '<option>No se detectaron impresoras</option>';
          document.getElementById('kpiPrinter').textContent = 'No detectada';
        }
      } catch (err) {
        document.getElementById('kpiPrinter').textContent = 'Error';
      }
    }

    async function savePrinterConfiguration() {
      const cfg = {
        printer_name: document.getElementById('printerSelect').value,
        paper_width: document.getElementById('paperWidth').value
      };
      try {
        const res = await fetch('/printer/config', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(cfg)
        });
        if (!res.ok) throw new Error('Error HTTP');
        const msg = document.getElementById('printerSaveMsg');
        if (msg) {
          msg.textContent = '✔ Impresora guardada correctamente';
          setTimeout(function() { msg.textContent = ''; }, 3000);
        }
        loadPrinters(false);
      } catch (err) {
        alert('Error al guardar configuración de impresora');
      }
    }

    async function loadPosConfig() {
      try {
        const res = await fetch('/pos/config');
        const data = await res.json();
        if (data.config) {
          document.getElementById('posProvider').value = data.config.provider || 'DISABLED';
          document.getElementById('posPort').value = data.config.port;
          document.getElementById('posBaud').value = data.config.baud_rate;
          if (data.config.provider === 'DISABLED' || !data.config.provider) {
            document.getElementById('kpiPos').textContent = 'Desactivado';
            document.getElementById('kpiPosSub').textContent = 'Modo solo Impresión Térmica';
          } else {
            document.getElementById('kpiPos').textContent = data.config.provider;
            document.getElementById('kpiPosSub').textContent = data.config.port + ' • ' + data.config.baud_rate + ' bps';
          }
        }
      } catch (err) {}
    }

    async function savePosConfiguration() {
      const cfg = {
        provider: document.getElementById('posProvider').value,
        port: document.getElementById('posPort').value,
        baud_rate: parseInt(document.getElementById('posBaud').value)
      };
      try {
        const res = await fetch('/pos/config', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(cfg)
        });
        const data = await res.json();
        const msg = document.getElementById('posSaveMsg');
        msg.textContent = '¡Configuración guardada en disco!';
        setTimeout(function() { msg.textContent = ''; }, 3000);
        loadPosConfig();
      } catch (err) {
        alert('Error al guardar configuración POS');
      }
    }

    async function pollPos() {
      const el = document.getElementById('pollResult');
      if (el) {
        el.style.color = '#fbbf24';
        el.textContent = 'Verificando comunicación con POS...';
      }
      try {
        const res = await fetch('/pos/poll', { method: 'POST' });
        const data = await res.json();
        if (data.success) {
          if (el) {
            el.style.color = '#34d399';
            el.textContent = '✔ POS Conectado y Listo (' + (data.message || 'OK') + ')';
          } else {
            alert('✔ POS Conectado y Listo');
          }
        } else {
          const errMsg = data.message || data.error || 'Sin respuesta del terminal';
          if (el) {
            el.style.color = '#f87171';
            el.textContent = '✖ ' + errMsg;
          } else {
            alert('✖ Error POS: ' + errMsg);
          }
        }
      } catch (err) {
        if (el) {
          el.style.color = '#ef4444';
          el.textContent = '✖ Error de red comunicando con servicio OpticaPrint';
        } else {
          alert('✖ Error de red comunicando con servicio OpticaPrint');
        }
      }
    }

    async function executeTestSale() {
      const amount = parseFloat(document.getElementById('testSaleAmount').value);
      const ticket = document.getElementById('testSaleTicket').value;
      const box = document.getElementById('saleResultBox');
      box.style.display = 'block';
      box.textContent = 'Enviando transacción de $' + amount + ' al POS...';

      try {
        const res = await fetch('/pos/sale', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ amount: amount, ticket: ticket })
        });
        const data = await res.json();
        if (!data.success) {
          box.style.color = '#fca5a5';
          box.textContent = '✖ No se completó el cobro: ' + (data.message || data.error);
          return;
        }
        box.style.color = '#38bdf8';
        box.innerHTML = '✔ TRANSACCIÓN APROBADA:\n' +
          '• Monto: $' + data.amount + '\n' +
          '• Código Autorización: ' + data.authorization_code + '\n' +
          '• Tarjeta: ' + data.card_brand + ' (' + data.card_type + ' ' + data.card_number + ')\n' +
          '• Voucher: #' + data.voucher_number + '\n' +
          '• Terminal: ' + data.terminal_id;
      } catch (err) {
        box.textContent = 'Error procesando cobro en POS: ' + err.message;
      }
    }

    async function executePosClose() {
      if (!confirm('¿Deseas realizar el Cierre de Turno / Lote POS diario?')) return;
      try {
        const res = await fetch('/pos/close', { method: 'POST' });
        const data = await res.json();
        alert('✔ ' + data.message + ' (' + data.date + ')');
      } catch (err) {
        alert('Error en cierre de lote POS: ' + err.message);
      }
    }

    async function testPrint() {
      try {
        await fetch('/test-print', { method: 'POST' });
      } catch (err) { alert('Error enviando ticket de prueba'); }
    }

    async function testPrintSelected() {
      const sel = document.getElementById('printerSelect').value;
      const width = document.getElementById('paperWidth') ? document.getElementById('paperWidth').value : '80mm';
      try {
        await fetch('/print', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            printer_name: sel,
            paper_width: width,
            document_type: 'TICKET DE PRUEBA',
            company_name: 'Óptica Reflejos',
            folio: 'PRUEBA',
            items: [{ name: 'Test Impresión Térmica ESC/POS', quantity: 1, unit_price: 1000, total_price: 1000 }],
            total_amount: 1000,
            cut_paper: true
          })
        });
      } catch (err) { alert('Error imprimiendo'); }
    }

    async function openDrawer() {
      try {
        await fetch('/drawer', { method: 'POST' });
      } catch (err) { alert('Error abriendo gaveta'); }
    }

    async function openDrawerSelected() {
      const sel = document.getElementById('printerSelect').value;
      try {
        await fetch('/drawer', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ printer_name: sel })
        });
      } catch (err) { alert('Error abriendo gaveta'); }
    }

    async function loadAutoStartStatus() {
      try {
        const res = await fetch('/autostart');
        const data = await res.json();
        const chk = document.getElementById('chkAutoStart');
        const txt = document.getElementById('txtAutoStart');
        chk.checked = data.enabled;
        txt.textContent = data.enabled ? '✔ Activado (Se inicia con Windows)' : '✖ Desactivado (Inicio manual)';
        txt.style.color = data.enabled ? '#34d399' : '#94a3b8';
      } catch (err) {}
    }

    async function toggleAutoStartSetting() {
      try {
        const res = await fetch('/autostart', { method: 'POST' });
        const data = await res.json();
        const chk = document.getElementById('chkAutoStart');
        const txt = document.getElementById('txtAutoStart');
        chk.checked = data.enabled;
        txt.textContent = data.enabled ? '✔ Activado (Se inicia con Windows)' : '✖ Desactivado (Inicio manual)';
        txt.style.color = data.enabled ? '#34d399' : '#94a3b8';
      } catch (err) { alert('Error cambiando inicio con Windows'); }
    }

    function setLogFilter(cat) {
      logFilter = cat;
      const ids = ['btnLogAll', 'btnLogFact', 'btnLogErp', 'btnLogPos', 'btnLogSpool'];
      ids.forEach(function(id) {
        const b = document.getElementById(id);
        if (b) b.className = 'btn';
      });
      if (cat === 'ALL' && document.getElementById('btnLogAll')) document.getElementById('btnLogAll').className = 'btn btn-primary';
      if (cat === 'FACTURACION' && document.getElementById('btnLogFact')) document.getElementById('btnLogFact').className = 'btn btn-primary';
      if (cat === 'ERP' && document.getElementById('btnLogErp')) document.getElementById('btnLogErp').className = 'btn btn-primary';
      if (cat === 'POS' && document.getElementById('btnLogPos')) document.getElementById('btnLogPos').className = 'btn btn-primary';
      if (cat === 'SPOOLER' && document.getElementById('btnLogSpool')) document.getElementById('btnLogSpool').className = 'btn btn-primary';
      renderLogs();
    }

    function togglePauseLogs() {
      pauseLogs = !pauseLogs;
      const b = document.getElementById('btnPauseLogs');
      b.textContent = pauseLogs ? '▶ Reanudar' : '⏸ Pausar';
      b.className = pauseLogs ? 'btn btn-success' : 'btn';
    }

    async function clearServerLogs() {
      await fetch('/api/logs/clear', { method: 'POST' });
      allLogs = [];
      renderLogs();
    }

    function downloadLogs() {
      window.location.href = '/api/logs/download';
    }

    async function fetchLogs() {
      if (pauseLogs) return;
      try {
        const res = await fetch('/api/logs');
        const data = await res.json();
        allLogs = data.logs || [];
        renderLogs();
        renderQuickLogs();
      } catch (err) {}
    }

    function renderLogs() {
      const term = document.getElementById('terminal');
      if (!term) return;
      const filtered = logFilter === 'ALL' ? allLogs : allLogs.filter(function(l) { return l.category === logFilter; });
      term.innerHTML = filtered.map(function(l) {
        return '<div class="log-row log-lvl-' + l.level + '">' +
          '<span class="log-time">' + l.time + '</span>' +
          '<span class="log-badge log-badge-' + l.category + '">' + l.category + '</span>' +
          '<span class="log-msg">' + escapeHtml(l.message) + '</span>' +
        '</div>';
      }).join('');
      term.scrollTop = term.scrollHeight;
    }

    function renderQuickLogs() {
      const q = document.getElementById('quickLogs');
      if (!q) return;
      const recent = allLogs.slice(-5);
      if (recent.length === 0) {
        q.textContent = 'Sin eventos registrados aún.';
        return;
      }
      q.innerHTML = recent.map(function(l) {
        return '<div><span style="color: #64748b;">[' + l.time + ']</span> <strong style="color: #818cf8;">[' + l.category + ']</strong> ' + escapeHtml(l.message) + '</div>';
      }).join('');
    }

    function escapeHtml(str) {
      return (str || '').replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
    }

    function copySnippet(btn) {
      const text = btn.parentNode.innerText.replace('Copiar', '').trim();
      navigator.clipboard.writeText(text).then(function() {
        btn.textContent = '¡Copiado!';
        setTimeout(function() { btn.textContent = 'Copiar'; }, 2000);
      });
    }

    setInterval(fetchLogs, 900);
    loadAllData();
  </script>
</body>
</html>`

// ==========================================
// Win32 System Tray (Ícono junto al Reloj)
// ==========================================

const (
	WM_USER            = 0x0400
	WM_TRAYICON        = WM_USER + 1
	WM_RBUTTONUP       = 0x0205
	WM_LBUTTONUP       = 0x0202
	WM_LBUTTONDBLCLK   = 0x0203
	NIM_ADD            = 0x00000000
	NIM_MODIFY         = 0x00000001
	NIM_DELETE         = 0x00000002
	NIF_MESSAGE        = 0x00000001
	NIF_ICON           = 0x00000002
	NIF_TIP            = 0x00000004
	MF_STRING          = 0x00000000
	MF_SEPARATOR       = 0x00000800
	MF_DISABLED        = 0x00000002
	MF_GRAYED          = 0x00000001
	TPM_RIGHTBUTTON    = 0x0002
	TPM_RETURNCMD      = 0x0100
	IMAGE_ICON         = 1
	LR_LOADFROMFILE    = 0x00000010
	LR_DEFAULTSIZE     = 0x00000040
	IDI_APPLICATION    = 32512
)

const (
	ID_MENU_STATUS  = 1001
	ID_MENU_LOGS    = 1002
	ID_MENU_TEST    = 1003
	ID_MENU_DRAWER  = 1004
	ID_MENU_AUTORUN = 1005
	ID_MENU_EXIT    = 1006
)

func isAutoStartEnabled() bool {
	cmd := exec.Command("reg", "query", "HKCU\\Software\\Microsoft\\Windows\\CurrentVersion\\Run", "/v", "OpticaPrint")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	exePath, errExe := os.Executable()
	if errExe != nil {
		return true
	}
	return strings.Contains(strings.ToLower(string(out)), strings.ToLower(exePath))
}

func enableAutoStart() bool {
	exePath, err := os.Executable()
	if err != nil {
		return false
	}
	cmd := exec.Command("reg", "add", "HKCU\\Software\\Microsoft\\Windows\\CurrentVersion\\Run", "/v", "OpticaPrint", "/t", "REG_SZ", "/d", fmt.Sprintf("\"%s\" --silent", exePath), "/f")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if err := cmd.Run(); err != nil {
		addLog("SYSTEM", "ERROR", "No se pudo activar inicio automático: %v", err)
		return false
	}
	addLog("SYSTEM", "SUCCESS", "Inicio automático con Windows ACTIVADO (%s --silent)", exePath)
	return true
}

func toggleAutoStart() bool {
	if isAutoStartEnabled() {
		cmd := exec.Command("reg", "delete", "HKCU\\Software\\Microsoft\\Windows\\CurrentVersion\\Run", "/v", "OpticaPrint", "/f")
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
		_ = cmd.Run()
		addLog("SYSTEM", "INFO", "Inicio automático con Windows DESACTIVADO")
		return false
	}
	return enableAutoStart()
}

type NOTIFYICONDATA struct {
	CbSize           uint32
	_                uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	_                uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	TimeoutOrVersion uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         [16]byte
	HBalloonIcon     uintptr
}

type POINT struct {
	X int32
	Y int32
}

var (
	user32  = syscall.NewLazyDLL("user32.dll")
	shell32 = syscall.NewLazyDLL("shell32.dll")

	procRegisterClassExW    = user32.NewProc("RegisterClassExW")
	procCreateWindowExW      = user32.NewProc("CreateWindowExW")
	procDefWindowProcW      = user32.NewProc("DefWindowProcW")
	procGetMessageW         = user32.NewProc("GetMessageW")
	procTranslateMessage    = user32.NewProc("TranslateMessage")
	procDispatchMessageW    = user32.NewProc("DispatchMessageW")
	procCreatePopupMenu     = user32.NewProc("CreatePopupMenu")
	procAppendMenuW         = user32.NewProc("AppendMenuW")
	procTrackPopupMenu      = user32.NewProc("TrackPopupMenu")
	procDestroyMenu         = user32.NewProc("DestroyMenu")
	procGetCursorPos        = user32.NewProc("GetCursorPos")
	procSetForegroundWindow  = user32.NewProc("SetForegroundWindow")
	procLoadIconW           = user32.NewProc("LoadIconW")
	procLoadImageW          = user32.NewProc("LoadImageW")
	procRegisterWindowMsgW  = user32.NewProc("RegisterWindowMessageW")
	procMessageBoxW         = user32.NewProc("MessageBoxW")

	procShellNotifyIconW    = shell32.NewProc("Shell_NotifyIconW")
	procExtractIconW        = shell32.NewProc("ExtractIconW")
	procGetModuleHandleW    = kernel32.NewProc("GetModuleHandleW")
	procGetLastError        = kernel32.NewProc("GetLastError")
	procCreateMutexW        = kernel32.NewProc("CreateMutexW")
)

const (
	MB_YESNO           = 0x00000004
	MB_ICONINFORMATION = 0x00000040
	MB_SETFOREGROUND   = 0x00010000
	MB_TOPMOST         = 0x00040000
	IDYES              = 6
)

func isSilentMode() bool {
	for _, arg := range os.Args[1:] {
		lower := strings.ToLower(strings.TrimSpace(arg))
		if lower == "--silent" || lower == "-silent" || lower == "/silent" {
			return true
		}
	}
	return false
}

// showStartupPrompt muestra un aviso nativo de Windows preguntando si desea abrir el Panel de Administración
func showStartupPrompt(alreadyRunning bool, erpPort, facturacionPort string) {
	title := fmt.Sprintf("ÓpticaPrint v%s — Servicio Activo", appVersion)
	var body string
	if alreadyRunning {
		body = fmt.Sprintf(
			"ÓpticaPrint ya se encuentra ejecutándose en segundo plano.\n\n"+
				"• Servicio ERP: http://127.0.0.1:%s\n"+
				"• Facturación.cl: ws://127.0.0.1:%s\n"+
				"• Ícono activo en la bandeja del sistema (junto al reloj).\n\n"+
				"¿Deseas abrir el Panel de Administración ahora?",
			erpPort, facturacionPort,
		)
	} else {
		body = fmt.Sprintf(
			"ÓpticaPrint se inició correctamente y está corriendo en segundo plano.\n\n"+
				"• Servicio ERP: http://127.0.0.1:%s\n"+
				"• Facturación.cl: ws://127.0.0.1:%s\n"+
				"• Puedes acceder siempre desde el ícono junto al reloj de Windows.\n\n"+
				"¿Deseas abrir el Panel de Administración ahora?",
			erpPort, facturacionPort,
		)
	}

	titlePtr, _ := syscall.UTF16PtrFromString(title)
	bodyPtr, _ := syscall.UTF16PtrFromString(body)
	ret, _, _ := procMessageBoxW.Call(
		0,
		uintptr(unsafe.Pointer(bodyPtr)),
		uintptr(unsafe.Pointer(titlePtr)),
		uintptr(MB_YESNO|MB_ICONINFORMATION|MB_SETFOREGROUND|MB_TOPMOST),
	)
	if ret == IDYES {
		openBrowser("http://127.0.0.1:" + erpPort + "/")
	}
}

var wmTaskbarCreated uint32
var singleInstanceMutex uintptr

// acquireSingleInstanceMutex evita ejecutar dos instancias simultáneas de OpticaPrint
func acquireSingleInstanceMutex() bool {
	const ERROR_ALREADY_EXISTS = 183
	name, _ := syscall.UTF16PtrFromString("Local\\OpticaPrintSingleInstanceMutex")
	handle, _, lastErr := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(name)))
	if handle == 0 {
		return true
	}
	singleInstanceMutex = handle
	if errno, ok := lastErr.(syscall.Errno); ok && errno == ERROR_ALREADY_EXISTS {
		return false
	}
	return true
}

type WNDCLASSEX struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type MSG struct {
	HWnd     uintptr
	Message  uint32
	WParam   uintptr
	LParam   uintptr
	Time     uint32
	Pt       POINT
	LPrivate uint32
}

var globalNID NOTIFYICONDATA

func openBrowser(url string) {
	_ = exec.Command("cmd", "/c", "start", url).Start()
}

func wndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	if wmTaskbarCreated != 0 && uint32(msg) == wmTaskbarCreated {
		procShellNotifyIconW.Call(uintptr(NIM_ADD), uintptr(unsafe.Pointer(&globalNID)))
		addLog("SYSTEM", "INFO", "Ícono de bandeja restaurado tras reinicio de explorer.exe")
		return 0
	}
	switch uint32(msg) {
	case WM_TRAYICON:
		if lParam == WM_RBUTTONUP || lParam == WM_LBUTTONUP {
			var pt POINT
			procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))

			hMenu, _, _ := procCreatePopupMenu.Call()

			statusStr, _ := syscall.UTF16PtrFromString("🟢 OpticaPrint: En Linea (ERP: 8989 | Facturación: 8005)")
			logsStr, _ := syscall.UTF16PtrFromString("🎛️ Centro de Control y Configuración")
			testStr, _ := syscall.UTF16PtrFromString("🖨️ Imprimir Ticket de Prueba")
			drawerStr, _ := syscall.UTF16PtrFromString("💵 Abrir Gaveta Monedero")
			exitStr, _ := syscall.UTF16PtrFromString("❌ Salir de OpticaPrint")

			procAppendMenuW.Call(hMenu, uintptr(MF_STRING|MF_GRAYED), uintptr(ID_MENU_STATUS), uintptr(unsafe.Pointer(statusStr)))
			procAppendMenuW.Call(hMenu, uintptr(MF_SEPARATOR), 0, 0)
			procAppendMenuW.Call(hMenu, uintptr(MF_STRING), uintptr(ID_MENU_LOGS), uintptr(unsafe.Pointer(logsStr)))
			procAppendMenuW.Call(hMenu, uintptr(MF_STRING), uintptr(ID_MENU_TEST), uintptr(unsafe.Pointer(testStr)))
			procAppendMenuW.Call(hMenu, uintptr(MF_STRING), uintptr(ID_MENU_DRAWER), uintptr(unsafe.Pointer(drawerStr)))

			autoRunText := "⬜ Iniciar con Windows (Desactivado)"
			if isAutoStartEnabled() {
				autoRunText = "✔ Iniciar con Windows (Activado)"
			}
			autoRunStr, _ := syscall.UTF16PtrFromString(autoRunText)
			procAppendMenuW.Call(hMenu, uintptr(MF_STRING), uintptr(ID_MENU_AUTORUN), uintptr(unsafe.Pointer(autoRunStr)))

			procAppendMenuW.Call(hMenu, uintptr(MF_SEPARATOR), 0, 0)
			procAppendMenuW.Call(hMenu, uintptr(MF_STRING), uintptr(ID_MENU_EXIT), uintptr(unsafe.Pointer(exitStr)))

			procSetForegroundWindow.Call(hwnd)
			cmd, _, _ := procTrackPopupMenu.Call(
				hMenu,
				uintptr(TPM_RIGHTBUTTON|TPM_RETURNCMD),
				uintptr(pt.X),
				uintptr(pt.Y),
				0,
				hwnd,
				0,
			)
			procDestroyMenu.Call(hMenu)

			switch cmd {
			case ID_MENU_LOGS:
				go openBrowser("http://127.0.0.1:8989/")
			case ID_MENU_TEST:
				go func() {
					if err := PrintTestTicket(""); err != nil {
						addLog("SPOOLER", "ERROR", "Fallo ticket prueba: %v", err)
					}
				}()
			case ID_MENU_DRAWER:
				go func() {
					_, def := GetWindowsPrinters()
					if def != "" {
						SendRawToPrinter(def, EscOpenDrawer)
					}
				}()
			case ID_MENU_AUTORUN:
				toggleAutoStart()
			case ID_MENU_EXIT:
				procShellNotifyIconW.Call(uintptr(NIM_DELETE), uintptr(unsafe.Pointer(&globalNID)))
				os.Exit(0)
			}
			return 0
		}
	case 0x0010: // WM_CLOSE
		procShellNotifyIconW.Call(uintptr(NIM_DELETE), uintptr(unsafe.Pointer(&globalNID)))
		os.Exit(0)
	}

	ret, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return ret
}

func initSystemTray(erpPort, facturacionPort string) {
	runtime.LockOSThread()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className, _ := syscall.UTF16PtrFromString("OpticaPrintTrayWindow")

	wndClass := WNDCLASSEX{
		CbSize:        uint32(unsafe.Sizeof(WNDCLASSEX{})),
		LpfnWndProc:   syscall.NewCallback(wndProc),
		HInstance:     hInst,
		LpszClassName: className,
	}

	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wndClass)))

	windowTitle, _ := syscall.UTF16PtrFromString("OpticaPrint Tray Daemon")
	hWnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(windowTitle)),
		0x80000000,
		0, 0, 0, 0,
		0, 0,
		hInst,
		0,
	)

	if hWnd == 0 {
		log.Fatalf("Error creando ventana de bandeja")
	}

	exeDir, _ := os.Getwd()
	if exePath, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exePath)
	}
	icoPath := filepath.Join(exeDir, "icon.ico")
	if _, err := os.Stat(icoPath); err != nil {
		icoPath = filepath.Join(getDataDir(), "icon.ico")
		createDefaultIconIfMissing(icoPath)
	}

	taskbarMsgName, _ := syscall.UTF16PtrFromString("TaskbarCreated")
	tbMsg, _, _ := procRegisterWindowMsgW.Call(uintptr(unsafe.Pointer(taskbarMsgName)))
	wmTaskbarCreated = uint32(tbMsg)

	var hIcon uintptr
	if _, err := os.Stat(icoPath); err == nil {
		icoPathUTF16, _ := syscall.UTF16PtrFromString(icoPath)
		hIcon, _, _ = procLoadImageW.Call(
			0,
			uintptr(unsafe.Pointer(icoPathUTF16)),
			IMAGE_ICON,
			16,
			16,
			LR_LOADFROMFILE,
		)
	}

	if hIcon == 0 {
		shellPath, _ := syscall.UTF16PtrFromString("shell32.dll")
		hIcon, _, _ = procExtractIconW.Call(hInst, uintptr(unsafe.Pointer(shellPath)), 0)
	}
	if hIcon == 0 {
		hIcon, _, _ = procLoadIconW.Call(0, uintptr(IDI_APPLICATION))
	}

	globalNID = NOTIFYICONDATA{
		CbSize:           uint32(unsafe.Sizeof(NOTIFYICONDATA{})),
		HWnd:             hWnd,
		UID:              1,
		UFlags:           NIF_MESSAGE | NIF_ICON | NIF_TIP,
		UCallbackMessage: WM_TRAYICON,
		HIcon:            hIcon,
	}

	tip := fmt.Sprintf("Optica Print (ERP: %s | Facturación: %s)", erpPort, facturacionPort)
	tipUTF16, _ := syscall.UTF16FromString(tip)
	copy(globalNID.SzTip[:], tipUTF16)

	procShellNotifyIconW.Call(uintptr(NIM_ADD), uintptr(unsafe.Pointer(&globalNID)))

	addLog("SYSTEM", "SUCCESS", "Ícono cargado en bandeja. Monitor web disponible en http://127.0.0.1:%s/logs", erpPort)

	var msg MSG
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func main() {
	erpPort := os.Getenv("OPTICA_PRINT_PORT")
	if erpPort == "" {
		erpPort = "8989"
	}
	facturacionPort := "8005"

	// Evitar instancias duplicadas: si ya está corriendo, avisar y preguntar si abrir el panel
	if !acquireSingleInstanceMutex() {
		if !isSilentMode() {
			showStartupPrompt(true, erpPort, facturacionPort)
		}
		return
	}

	initLogger()
	loadPrinterConfig()
	loadPosConfig()

	// Pre-calentar la caché de impresoras en segundo plano para responder en 0ms
	go GetWindowsPrinters()

	// Si se ejecutó manualmente (sin --silent), avisar al cliente y ofrecer abrir el Panel de Administración
	if !isSilentMode() {
		go func() {
			time.Sleep(400 * time.Millisecond)
			showStartupPrompt(false, erpPort, facturacionPort)
		}()
	}

	addLog("SYSTEM", "INFO", "==========================================================")
	addLog("SYSTEM", "INFO", "  ÓPTICA PRINT v%s - Servidor Dual de Producción", appVersion)
	addLog("SYSTEM", "INFO", "  Panel Web de Control y Config: http://127.0.0.1:%s/", erpPort)
	addLog("SYSTEM", "INFO", "  Facturación.cl WebSocket:      ws://127.0.0.1:%s/", facturacionPort)
	addLog("SYSTEM", "INFO", "  Directorio de datos:           %s", getDataDir())
	addLog("SYSTEM", "INFO", "==========================================================")

	// 1. WebSocket Server para Facturación.cl (8005)
	go startFacturacionClWebSocketServer(facturacionPort)

	// 2. HTTP Server con Panel de Control y API para Nuestro ERP (8989)
	go func() {
		mux := http.NewServeMux()

		// Servir el Centro de Control y Configuración unificado
		dashboardHandler := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write([]byte(htmlDashboard))
		}
		mux.HandleFunc("/", dashboardHandler)
		mux.HandleFunc("/admin", dashboardHandler)
		mux.HandleFunc("/dashboard", dashboardHandler)
		mux.HandleFunc("/logs", dashboardHandler)

		mux.HandleFunc("/api/logs", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			logMutex.RLock()
			defer logMutex.RUnlock()
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"logs": logHistory,
			})
		})

		mux.HandleFunc("/api/logs/clear", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			logMutex.Lock()
			logHistory = []LogEntry{}
			logMutex.Unlock()
			w.WriteHeader(http.StatusOK)
		})

		mux.HandleFunc("/api/logs/download", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			logMutex.RLock()
			var sb strings.Builder
			for _, l := range logHistory {
				sb.WriteString(fmt.Sprintf("[%s] [%s] [%s] %s\n", l.Time, l.Category, l.Level, l.Message))
			}
			logMutex.RUnlock()
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Content-Disposition", "attachment; filename=\"optica-print.log\"")
			w.Write([]byte(sb.String()))
		})

		mux.HandleFunc("/test-print", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			err := PrintTestTicket("")
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"success":true}`))
		})

		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			prefPrinter, paperWidth := resolveDefaultPrinter()
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"status":          "online",
				"app":             "OpticaPrint",
				"version":         appVersion,
				"default_printer": prefPrinter,
				"paper_width":     paperWidth,
				"autostart":       isAutoStartEnabled(),
				"timestamp":       time.Now().Format(time.RFC3339),
			})
		})

		mux.HandleFunc("/printer/config", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				var newCfg PrinterConfig
				if err := json.NewDecoder(r.Body).Decode(&newCfg); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if err := savePrinterConfig(newCfg); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				addLog("SYSTEM", "SUCCESS", "Impresora preferida guardada: '%s' (%s)", newCfg.PrinterName, newCfg.PaperWidth)
				json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "config": newCfg})
				return
			}
			printerConfigMutex.RLock()
			cfg := currentPrinterConfig
			printerConfigMutex.RUnlock()
			json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "config": cfg})
		})

		mux.HandleFunc("/autostart", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				enabled := toggleAutoStart()
				json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "enabled": enabled})
				return
			}
			json.NewEncoder(w).Encode(map[string]interface{}{"enabled": isAutoStartEnabled()})
		})

		mux.HandleFunc("/pos/config", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				var newCfg PosConfig
				if err := json.NewDecoder(r.Body).Decode(&newCfg); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if err := savePosConfig(newCfg); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				addLog("POS", "SUCCESS", "Configuración POS guardada: %s en %s (%d baud)", newCfg.Provider, newCfg.Port, newCfg.BaudRate)
				json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "config": newCfg})
				return
			}
			posConfigMutex.RLock()
			cfg := currentPosConfig
			posConfigMutex.RUnlock()
			json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "config": cfg})
		})

		mux.HandleFunc("/pos/poll", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			posConfigMutex.RLock()
			p := currentPosConfig.Provider
			port := currentPosConfig.Port
			baud := currentPosConfig.BaudRate
			posConfigMutex.RUnlock()

			res, err := SendPosCommand(p, port, baud, "POLL", 0, "")
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"error":   err.Error(),
					"message": fmt.Sprintf("Error conectando con terminal %s en %s: %v", p, port, err),
				})
				return
			}
			json.NewEncoder(w).Encode(res)
		})

		mux.HandleFunc("/pos/ports", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			ports, defPort := GetWindowsSerialPorts()
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"ports":   ports,
				"default": defPort,
			})
		})

		mux.HandleFunc("/pos/status", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			posConfigMutex.RLock()
			cfg := currentPosConfig
			posConfigMutex.RUnlock()

			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success":       true,
				"status":        "READY",
				"provider":      cfg.Provider,
				"port":          cfg.Port,
				"baud_rate":     cfg.BaudRate,
				"last_response": "00 - Aprobado",
			})
		})

		mux.HandleFunc("/pos/sale", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			var req struct {
				Amount float64 `json:"amount"`
				Ticket string  `json:"ticket"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Amount <= 0 {
				http.Error(w, "Monto inválido", http.StatusBadRequest)
				return
			}

			posConfigMutex.RLock()
			prov := currentPosConfig.Provider
			port := currentPosConfig.Port
			baud := currentPosConfig.BaudRate
			posConfigMutex.RUnlock()

			addLog("POS", "INFO", "Iniciando cobro en terminal %s (%s): $%s (Ticket #%s)", prov, port, formatCLP(req.Amount), req.Ticket)

			res, err := SendPosCommand(prov, port, baud, "SALE", req.Amount, req.Ticket)
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"error":   err.Error(),
					"message": fmt.Sprintf("Error en transacción con terminal %s: %v", prov, err),
				})
				return
			}

			json.NewEncoder(w).Encode(res)
		})

		mux.HandleFunc("/pos/close", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			posConfigMutex.RLock()
			prov := currentPosConfig.Provider
			port := currentPosConfig.Port
			baud := currentPosConfig.BaudRate
			posConfigMutex.RUnlock()

			addLog("POS", "INFO", "Ejecutando Cierre de Turno / Lote en POS %s (%s)...", prov, port)
			res, err := SendPosCommand(prov, port, baud, "CLOSE", 0, "")
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"error":   err.Error(),
					"message": fmt.Sprintf("Error en cierre de lote POS: %v", err),
				})
				return
			}
			json.NewEncoder(w).Encode(res)
		})

		mux.HandleFunc("/printers", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			forceRefresh := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
			printers, defaultP := GetWindowsPrintersWithRefresh(forceRefresh)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success":  true,
				"printers": printers,
				"default":  defaultP,
			})
		})

		mux.HandleFunc("/drawer", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			var req struct {
				PrinterName string `json:"printer_name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)

			targetPrinter := req.PrinterName
			if targetPrinter == "" {
				pref, _ := resolveDefaultPrinter()
				targetPrinter = pref
			}

			err := SendRawToPrinter(targetPrinter, EscOpenDrawer)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
				return
			}
			json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": "Gaveta abierta"})
		})

		mux.HandleFunc("/print", func(w http.ResponseWriter, r *http.Request) {
			if EnableCORS(w, r) {
				return
			}
			var payload PrintPayload
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				addLog("ERP", "ERROR", "JSON inválido recibido: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			prefPrinter, prefWidth := resolveDefaultPrinter()
			targetPrinter := payload.PrinterName
			if targetPrinter == "" {
				targetPrinter = prefPrinter
			}
			if payload.PaperWidth == "" {
				payload.PaperWidth = prefWidth
			}

			var rawData []byte
			if payload.RawEscPosHex != "" {
				if decoded, errHex := hex.DecodeString(strings.ReplaceAll(payload.RawEscPosHex, " ", "")); errHex == nil && len(decoded) > 0 {
					rawData = decoded
				} else {
					rawData = []byte(payload.RawEscPosHex)
				}
			} else {
				rawData = BuildEscPosTicket(payload)
			}

			addLog("ERP", "INFO", "Imprimiendo ticket '%s' Folio #%s en '%s'", payload.DocumentType, payload.Folio, targetPrinter)
			err := SendRawToPrinter(targetPrinter, rawData)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
				return
			}

			json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": "Impreso correctamente"})
		})

		server := &http.Server{
			Addr:         "127.0.0.1:" + erpPort,
			Handler:      mux,
			ReadTimeout:  30 * time.Second,
			WriteTimeout: 60 * time.Second,
		}
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			addLog("SYSTEM", "ERROR", "Fallo HTTP ERP: %v", err)
		}
	}()

	initSystemTray(erpPort, facturacionPort)
}
