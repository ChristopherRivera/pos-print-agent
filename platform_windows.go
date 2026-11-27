//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"log"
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

func getPlatformFallbackDataDir() string {
	if localApp := os.Getenv("LOCALAPPDATA"); localApp != "" {
		fallback := filepath.Join(localApp, "OpticaPrint")
		_ = os.MkdirAll(fallback, 0755)
		return fallback
	}
	return ""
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

	var dcb DCB
	dcb.DCBlength = uint32(unsafe.Sizeof(dcb))
	r1, _, _ := procGetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(&dcb)))
	if r1 != 0 {
		dcb.BaudRate = uint32(baudRate)
		dcb.ByteSize = 8
		dcb.Parity = 0
		dcb.StopBits = 0
		dcb.Flags = 1 | (1 << 4) | (1 << 12)
		procSetCommState.Call(uintptr(h), uintptr(unsafe.Pointer(&dcb)))
	}

	const SETDTR = 5
	const SETRTS = 3
	procEscapeCommFunction.Call(uintptr(h), uintptr(SETDTR))
	procEscapeCommFunction.Call(uintptr(h), uintptr(SETRTS))

	var timeouts COMMTIMEOUTS
	timeouts.ReadIntervalTimeout = 100
	timeouts.ReadTotalTimeoutMultiplier = 10
	timeouts.ReadTotalTimeoutConstant = timeoutMs
	timeouts.WriteTotalTimeoutMultiplier = 0
	timeouts.WriteTotalTimeoutConstant = 0
	procSetCommTimeouts.Call(uintptr(h), uintptr(unsafe.Pointer(&timeouts)))

	var commErrors uint32
	procClearCommError.Call(uintptr(h), uintptr(unsafe.Pointer(&commErrors)), 0)
	procPurgeComm.Call(uintptr(h), uintptr(0x000F))

	var bytesWritten uint32
	err = syscall.WriteFile(h, data, &bytesWritten, nil)
	if err != nil {
		return nil, fmt.Errorf("error escribiendo en puerto %s: %w", portName, err)
	}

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

	if len(fullBuf) > 0 && timeoutMs > 5000 && strings.Contains(string(fullBuf), "Received") && !strings.Contains(string(fullBuf), "FunctionCode") {
		var extraRead uint32
		_ = syscall.ReadFile(h, buf, &extraRead, nil)
		if extraRead > 0 {
			fullBuf = append(fullBuf, buf[:extraRead]...)
		}
	}

	return fullBuf, nil
}

// GetWindowsPrintersWithRefresh lista las impresoras en Windows con CREATE_NO_WINDOW
func GetWindowsPrintersWithRefresh(forceRefresh bool) ([]string, string) {
	cacheMutex.Lock()
	defer cacheMutex.Unlock()

	if !forceRefresh && len(cachedPrinters) > 0 && time.Since(cachePrintersTime) < 120*time.Second {
		return cachedPrinters, cachedDefault
	}

	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", "Get-CimInstance Win32_Printer | Select-Object -Property Name, Default | ConvertTo-Json")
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

// ==========================================
// Win32 System Tray & Inicio Automático
// ==========================================

const (
	WM_USER          = 0x0400
	WM_TRAYICON      = WM_USER + 1
	WM_RBUTTONUP     = 0x0205
	WM_LBUTTONUP     = 0x0202
	WM_LBUTTONDBLCLK = 0x0203
	NIM_ADD          = 0x00000000
	NIM_MODIFY       = 0x00000001
	NIM_DELETE       = 0x00000002
	NIF_MESSAGE      = 0x00000001
	NIF_ICON         = 0x00000002
	NIF_TIP          = 0x00000004
	MF_STRING        = 0x00000000
	MF_SEPARATOR     = 0x00000800
	MF_DISABLED      = 0x00000002
	MF_GRAYED        = 0x00000001
	TPM_RIGHTBUTTON  = 0x0002
	TPM_RETURNCMD    = 0x0100
	IMAGE_ICON       = 1
	LR_LOADFROMFILE  = 0x00000010
	LR_DEFAULTSIZE   = 0x00000040
	IDI_APPLICATION  = 32512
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
	procCreateWindowExW     = user32.NewProc("CreateWindowExW")
	procDefWindowProcW      = user32.NewProc("DefWindowProcW")
	procGetMessageW         = user32.NewProc("GetMessageW")
	procTranslateMessage    = user32.NewProc("TranslateMessage")
	procDispatchMessageW    = user32.NewProc("DispatchMessageW")
	procCreatePopupMenu     = user32.NewProc("CreatePopupMenu")
	procAppendMenuW         = user32.NewProc("AppendMenuW")
	procTrackPopupMenu      = user32.NewProc("TrackPopupMenu")
	procDestroyMenu         = user32.NewProc("DestroyMenu")
	procGetCursorPos        = user32.NewProc("GetCursorPos")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	procLoadIconW           = user32.NewProc("LoadIconW")
	procLoadImageW          = user32.NewProc("LoadImageW")
	procRegisterWindowMsgW  = user32.NewProc("RegisterWindowMessageW")
	procMessageBoxW         = user32.NewProc("MessageBoxW")

	procShellNotifyIconW = shell32.NewProc("Shell_NotifyIconW")
	procExtractIconW     = shell32.NewProc("ExtractIconW")
	procGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")
	procCreateMutexW     = kernel32.NewProc("CreateMutexW")
)

const (
	MB_YESNO           = 0x00000004
	MB_ICONINFORMATION = 0x00000040
	MB_SETFOREGROUND   = 0x00010000
	MB_TOPMOST         = 0x00040000
	IDYES              = 6
)

var wmTaskbarCreated uint32
var singleInstanceMutex uintptr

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
					pref, _ := resolveDefaultPrinter()
					if pref != "" {
						_ = SendRawToPrinter(pref, EscOpenDrawer)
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
	case 0x0010:
		procShellNotifyIconW.Call(uintptr(NIM_DELETE), uintptr(unsafe.Pointer(&globalNID)))
		os.Exit(0)
	}

	ret, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return ret
}

func runPlatformMainLoop(erpPort, facturacionPort string) {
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

	addLog("SYSTEM", "SUCCESS", "Ícono cargado en bandeja. Panel web disponible en http://127.0.0.1:%s/", erpPort)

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
