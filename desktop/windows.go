package main

import (
	"errors"
	"runtime"

	"github.com/wailsapp/wails/v3/pkg/application"

	"honshare/internal/ui"
)

func mainWindowOptions() application.WebviewWindowOptions {
	o := application.WebviewWindowOptions{
		Name: "main", Title: "HShare", Width: 980, Height: 700,
		MinWidth: 740, MinHeight: 540, EnableFileDrop: true, URL: "/?lang=" + language(),
	}
	configureFrame(&o)
	return o
}

func panelOptions(page string) (application.WebviewWindowOptions, error) {
	o := application.WebviewWindowOptions{
		Width: 550, Height: 610, MinWidth: 450, MinHeight: 420,
	}
	switch page {
	case "profile":
		o.Name, o.Title = "profile", ui.Text("本机资料 · HShare", "This PC · HShare")
	case "privacy", "sharing":
		o.Name, o.Title = "settings", ui.Text("设置 · HShare", "Settings · HShare")
		o.Width, o.Height = 590, 650
	default:
		return o, errors.New(ui.Text("未知窗口", "Unknown window"))
	}
	o.URL = "/?panel=" + page + "&lang=" + language()
	configureFrame(&o)
	return o, nil
}

// Keep WS_CAPTION and leave the top right transparent for DWM.
func configureFrame(o *application.WebviewWindowOptions) {
	if runtime.GOOS != "windows" {
		return
	}
	o.BackgroundType = application.BackgroundTypeTransparent
	if useMica {
		o.BackgroundType = application.BackgroundTypeTranslucent
		o.Windows.BackdropType = application.Mica
	}
}

// OpenPanel serialises lookup and creation on the UI thread. Each editor owns
// its draft until closed, even when the main window is sent to the tray.
func (d *Desktop) OpenPanel(page string) error {
	o, err := panelOptions(page)
	if err != nil {
		return err
	}
	application.InvokeSync(func() {
		if w, ok := d.app.Window.GetByName(o.Name); ok {
			if w.IsMinimised() {
				w.UnMinimise()
			}
			w.Focus()
			if o.Name == "settings" {
				w.EmitEvent("settings-page", page)
			}
			return
		}
		d.app.Window.NewWithOptions(o)
	})
	return nil
}
