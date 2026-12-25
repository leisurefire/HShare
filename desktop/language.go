package main

import "honshare/internal/ui"

// The low ten bits of a Windows LANGID identify the primary language.
// All Chinese regions and scripts use LANG_CHINESE. An unknown ID uses English.
func chineseUI(id uint16) bool { return id&0x3ff == 0x04 }

func language() string { return ui.Text("zh-CN", "en") }
