package main

import (
	"errors"
	"fmt"
	"unsafe"

	"bilibridge/internal/potplayer"
	"golang.org/x/sys/windows"
)

// OPENFILENAMEW, shared with the Windows common file dialog.
type openFileName struct {
	size                         uint32
	owner, instance              uintptr
	filter, customFilter         *uint16
	maxCustomFilter, filterIndex uint32
	file                         *uint16
	maxFile                      uint32
	fileTitle                    *uint16
	maxFileTitle                 uint32
	initialDir, title            *uint16
	flags                        uint32
	fileOffset, fileExtension    uint16
	defaultExtension             *uint16
	data, hook                   uintptr
	templateName                 *uint16
	reserved                     uintptr
	reservedFlags, flagsEx       uint32
}

func choosePlayer(owner uintptr) (string, error) {
	dialog := windows.NewLazySystemDLL("comdlg32.dll")
	filter := append(windows.StringToUTF16("PotPlayer 64 位"), windows.StringToUTF16("PotPlayerMini64.exe")...)
	filter = append(filter, 0)
	path := make([]uint16, 32768)
	const fileMustExist, pathMustExist, noChangeDir, hideReadOnly, explorer = 0x1000, 0x0800, 0x8, 0x4, 0x80000
	ofn := openFileName{
		size: uint32(unsafe.Sizeof(openFileName{})), owner: owner,
		filter: &filter[0], filterIndex: 1, file: &path[0], maxFile: uint32(len(path)),
		title: winText("选择 PotPlayerMini64.exe"),
		flags: fileMustExist | pathMustExist | noChangeDir | hideReadOnly | explorer,
	}
	if ok, _, _ := dialog.NewProc("GetOpenFileNameW").Call(uintptr(unsafe.Pointer(&ofn))); ok == 0 {
		if code, _, _ := dialog.NewProc("CommDlgExtendedError").Call(); code != 0 {
			return "", fmt.Errorf("无法打开文件选择窗口（错误码 %d）", code)
		}
		return "", nil // Cancel leaves the current setting untouched.
	}
	exe := windows.UTF16ToString(path)
	if !potplayer.IsPlayerExe(exe) {
		return "", errors.New("请选择 64 位播放器 PotPlayerMini64.exe。")
	}
	return exe, nil
}
