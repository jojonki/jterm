package main

import (
	"os"
	"syscall"
	"unsafe"
)

// Wails v2 はウィンドウに小アイコン(ICON_SMALL)しか設定せず、ウィンドウクラスのアイコンも
// exe に無いリソース(IDI_APPLICATION)を読もうとして空になる。タスクバーは大アイコン(ICON_BIG)を
// 使うため汎用アイコンになってしまうので、exe に埋め込まれたアイコン(リソース ID 3)を
// 大小それぞれの適切なサイズで読み込み、メインウィンドウに設定し直す。

var (
	user32                 = syscall.NewLazyDLL("user32.dll")
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procEnumWindows        = user32.NewProc("EnumWindows")
	procGetWindowThreadPID = user32.NewProc("GetWindowThreadProcessId")
	procGetClassNameW      = user32.NewProc("GetClassNameW")
	procLoadImageW         = user32.NewProc("LoadImageW")
	procSendMessageW       = user32.NewProc("SendMessageW")
	procSetClassLongPtrW   = user32.NewProc("SetClassLongPtrW")
	procGetSystemMetrics   = user32.NewProc("GetSystemMetrics")
	procGetSysMetricsDpi   = user32.NewProc("GetSystemMetricsForDpi")
	procGetDpiForWindow    = user32.NewProc("GetDpiForWindow")
	procGetModuleHandleW   = kernel32.NewProc("GetModuleHandleW")
)

const (
	appIconResID = 3 // wails build が exe に埋め込むアイコングループの ID
	imageIcon    = 1
	wmSetIcon    = 0x0080
	iconSmall    = 0
	iconBig      = 1
	gclpHIcon    = ^uintptr(13) // -14
	gclpHIconSm  = ^uintptr(33) // -34
	smCxIcon     = 11
	smCyIcon     = 12
	smCxSmIcon   = 49
	smCySmIcon   = 50
)

func applyWindowIcon() {
	hwnd := findMainWindow()
	if hwnd == 0 {
		return
	}
	inst, _, _ := procGetModuleHandleW.Call(0)

	metric := func(idx uintptr) uintptr {
		if procGetDpiForWindow.Find() == nil && procGetSysMetricsDpi.Find() == nil {
			if dpi, _, _ := procGetDpiForWindow.Call(hwnd); dpi != 0 {
				v, _, _ := procGetSysMetricsDpi.Call(idx, dpi)
				return v
			}
		}
		v, _, _ := procGetSystemMetrics.Call(idx)
		return v
	}
	load := func(cx, cy uintptr) uintptr {
		h, _, _ := procLoadImageW.Call(inst, appIconResID, imageIcon, cx, cy, 0)
		return h
	}

	if big := load(metric(smCxIcon), metric(smCyIcon)); big != 0 {
		procSendMessageW.Call(hwnd, wmSetIcon, iconBig, big)
		procSetClassLongPtrW.Call(hwnd, gclpHIcon, big)
	}
	if small := load(metric(smCxSmIcon), metric(smCySmIcon)); small != 0 {
		procSendMessageW.Call(hwnd, wmSetIcon, iconSmall, small)
		procSetClassLongPtrW.Call(hwnd, gclpHIconSm, small)
	}
}

// findMainWindow はこのプロセスが作った Wails のメインウィンドウ(クラス名 wailsWindow)を探す。
func findMainWindow() uintptr {
	pid := uint32(os.Getpid())
	var found uintptr
	cb := syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		var wpid uint32
		procGetWindowThreadPID.Call(hwnd, uintptr(unsafe.Pointer(&wpid)))
		if wpid != pid {
			return 1
		}
		buf := make([]uint16, 64)
		n, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if syscall.UTF16ToString(buf[:n]) == "wailsWindow" {
			found = hwnd
			return 0
		}
		return 1
	})
	procEnumWindows.Call(cb, 0)
	return found
}
