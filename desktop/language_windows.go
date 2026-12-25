package main

import "golang.org/x/sys/windows"

func systemChinese() bool {
	id, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetUserDefaultUILanguage").Call()
	return chineseUI(uint16(id))
}
