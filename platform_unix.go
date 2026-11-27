//go:build !windows

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	unixLockFile    *os.File
	serialPortMutex sync.Mutex
)

func getPlatformFallbackDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	var dir string
	if runtime.GOOS == "darwin" {
		dir = filepath.Join(home, "Library", "Application Support", "OpticaPrint")
	} else {
		dir = filepath.Join(home, ".local", "share", "OpticaPrint")
	}
	_ = os.MkdirAll(dir, 0755)
	return dir
}

// SendRawToPrinter envía bytes RAW vía CUPS (lp -o raw) en Linux/macOS o directo a /dev/usb/lp*
func SendRawToPrinter(printerName string, data []byte) error {
	if len(data) == 0 {
		addLog("SPOOLER", "WARN", "Se omitió envío vacío a impresora '%s'", printerName)
		return fmt.Errorf("datos de impresión vacíos")
	}
	if printerName == "" {
		return fmt.Errorf("nombre de impresora vacío")
	}

	// Soporte directo para dispositivos USB en Linux (/dev/usb/lp0)
	if strings.HasPrefix(printerName, "/dev/") {
		f, err := os.OpenFile(printerName, os.O_WRONLY, 0)
		if err != nil {
			addLog("SPOOLER", "ERROR", "Error abriendo dispositivo '%s': %v", printerName, err)
			return fmt.Errorf("no se pudo abrir %s (verifica permisos con sudo usermod -aG lp $USER): %w", printerName, err)
		}
		defer f.Close()
		n, err := f.Write(data)
		if err != nil {
			addLog("SPOOLER", "ERROR", "Error escribiendo en '%s': %v", printerName, err)
			return fmt.Errorf("error escribiendo en %s: %w", printerName, err)
		}
		addLog("SPOOLER", "SUCCESS", "Despachados %d bytes RAW directo a '%s' (OK)", n, printerName)
		return nil
	}

	// CUPS nativo (funciona igual en Linux y macOS)
	cmd := exec.Command("lp", "-d", printerName, "-o", "raw")
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.CombinedOutput()
	if err != nil {
		errText := strings.TrimSpace(string(out))
		addLog("SPOOLER", "ERROR", "Error CUPS enviando a '%s': %v (%s)", printerName, err, errText)
		return fmt.Errorf("error CUPS en '%s': %v (%s)", printerName, err, errText)
	}

	addLog("SPOOLER", "SUCCESS", "Despachados %d bytes en modo RAW vía CUPS a '%s' (OK)", len(data), printerName)
	return nil
}

// GetWindowsPrintersWithRefresh lista impresoras CUPS (lpstat -p -d) en Linux y macOS
func GetWindowsPrintersWithRefresh(forceRefresh bool) ([]string, string) {
	cacheMutex.Lock()
	defer cacheMutex.Unlock()

	if !forceRefresh && len(cachedPrinters) > 0 && time.Since(cachePrintersTime) < 120*time.Second {
		return cachedPrinters, cachedDefault
	}

	var printers []string
	var defaultPrinter string

	cmd := exec.Command("lpstat", "-p", "-d")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	out, err := cmd.Output()
	if err == nil {
		lines := strings.Split(string(out), "\n")
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "printer ") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					printers = append(printers, fields[1])
				}
			} else if strings.HasPrefix(line, "system default destination:") {
				parts := strings.SplitN(line, ":", 2)
				if len(parts) == 2 {
					defaultPrinter = strings.TrimSpace(parts[1])
				}
			}
		}
	}

	// En Linux, agregar también dispositivos USB directos /dev/usb/lp* si existen
	if runtime.GOOS == "linux" {
		if usbDevs, errGlob := filepath.Glob("/dev/usb/lp*"); errGlob == nil {
			for _, dev := range usbDevs {
				printers = append(printers, dev)
			}
		}
	}

	if defaultPrinter == "" && len(printers) > 0 {
		defaultPrinter = printers[0]
	}

	cachedPrinters = printers
	cachedDefault = defaultPrinter
	cachePrintersTime = time.Now()

	return printers, defaultPrinter
}

func GetWindowsSerialPorts() ([]SerialPortInfo, string) {
	var patterns []string
	if runtime.GOOS == "darwin" {
		patterns = []string{"/dev/cu.usb*", "/dev/tty.usb*"}
	} else {
		patterns = []string{"/dev/ttyUSB*", "/dev/ttyACM*"}
	}

	var ports []SerialPortInfo
	defaultPort := ""
	for _, pat := range patterns {
		matches, _ := filepath.Glob(pat)
		for _, m := range matches {
			ports = append(ports, SerialPortInfo{
				Port:        m,
				Name:        m,
				Description: "Dispositivo USB Serial",
				IsPos:       true,
			})
			if defaultPort == "" {
				defaultPort = m
			}
		}
	}
	return ports, defaultPort
}

func SendSerialData(portName string, baudRate int, data []byte, timeoutMs uint32) ([]byte, error) {
	serialPortMutex.Lock()
	defer serialPortMutex.Unlock()

	if timeoutMs == 0 {
		timeoutMs = 4000
	}

	f, err := os.OpenFile(portName, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, fmt.Errorf("no se pudo abrir el puerto serial %s: %w", portName, err)
	}
	defer f.Close()

	if _, err := f.Write(data); err != nil {
		return nil, fmt.Errorf("error escribiendo en %s: %w", portName, err)
	}

	ch := make(chan []byte, 1)
	go func() {
		buf := make([]byte, 2048)
		n, _ := f.Read(buf)
		if n > 0 {
			ch <- buf[:n]
		} else {
			ch <- nil
		}
	}()

	select {
	case resp := <-ch:
		return resp, nil
	case <-time.After(time.Duration(timeoutMs) * time.Millisecond):
		return nil, nil
	}
}

func getUnixAutoStartPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "LaunchAgents", "cl.opticaprint.agent.plist")
	}
	return filepath.Join(home, ".config", "autostart", "opticaprint.desktop")
}

func isAutoStartEnabled() bool {
	p := getUnixAutoStartPath()
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

func enableAutoStart() bool {
	exePath, err := os.Executable()
	if err != nil {
		return false
	}
	p := getUnixAutoStartPath()
	if p == "" {
		return false
	}
	_ = os.MkdirAll(filepath.Dir(p), 0755)

	var content string
	if runtime.GOOS == "darwin" {
		content = fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>cl.opticaprint.agent</string>
    <key>ProgramArguments</key>
    <array>
        <string>%s</string>
        <string>--silent</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <false/>
</dict>
</plist>
`, exePath)
	} else {
		content = fmt.Sprintf(`[Desktop Entry]
Type=Application
Version=1.0
Name=OpticaPrint
Comment=Agente Nativo de Impresion Termica ESC/POS y Facturacion.cl
Exec="%s" --silent
Terminal=false
X-GNOME-Autostart-enabled=true
`, exePath)
	}

	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		addLog("SYSTEM", "ERROR", "No se pudo activar inicio automático: %v", err)
		return false
	}
	addLog("SYSTEM", "SUCCESS", "Inicio automático ACTIVADO (%s)", p)
	return true
}

func toggleAutoStart() bool {
	p := getUnixAutoStartPath()
	if isAutoStartEnabled() {
		_ = os.Remove(p)
		addLog("SYSTEM", "INFO", "Inicio automático DESACTIVADO")
		return false
	}
	return enableAutoStart()
}

func acquireSingleInstanceMutex() bool {
	lockPath := filepath.Join(os.TempDir(), "opticaprint.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return true
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return false
	}
	unixLockFile = f
	return true
}

func openBrowser(url string) {
	if runtime.GOOS == "darwin" {
		_ = exec.Command("open", url).Start()
	} else {
		_ = exec.Command("xdg-open", url).Start()
	}
}

func showStartupPrompt(alreadyRunning bool, erpPort, facturacionPort string) {
	if alreadyRunning {
		fmt.Printf("ÓpticaPrint v%s ya está corriendo en http://127.0.0.1:%s/ — abriendo Panel de Control...\n", appVersion, erpPort)
		openBrowser("http://127.0.0.1:" + erpPort + "/")
		return
	}
	fmt.Printf("ÓpticaPrint v%s iniciado (ERP: http://127.0.0.1:%s/ | Facturación.cl: ws://127.0.0.1:%s/)\n", appVersion, erpPort, facturacionPort)
	openBrowser("http://127.0.0.1:" + erpPort + "/")
}

func runPlatformMainLoop(erpPort, facturacionPort string) {
	addLog("SYSTEM", "SUCCESS", "Agente activo en %s/%s. Panel web: http://127.0.0.1:%s/", runtime.GOOS, runtime.GOARCH, erpPort)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	addLog("SYSTEM", "INFO", "Deteniendo ÓpticaPrint limpiamente...")
	if unixLockFile != nil {
		_ = syscall.Flock(int(unixLockFile.Fd()), syscall.LOCK_UN)
		_ = unixLockFile.Close()
	}
}
