// Package ui selects user-facing strings. The desktop sets the language once
// before starting any services. Command-line clients keep their original text.
package ui

var English bool

func Text(zh, en string) string {
	if English {
		return en
	}
	return zh
}
