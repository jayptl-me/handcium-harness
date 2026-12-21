package main

import (
	"context"
	"embed"
	"log"

	"github.com/jayptl-me/handcium-harness/setup"
	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/mac"
)

//go:embed build/appicon.png
var _ embed.FS

func main() {
	handler := setup.NewWizardHandler(context.Background(), setup.DefaultRunner(), setup.DefaultPort, "", false)
	err := wails.Run(&options.App{
		Title:            "Handcium",
		Width:            560,
		Height:           720,
		MinWidth:         460,
		MinHeight:        600,
		DisableResize:    false,
		BackgroundColour: &options.RGBA{R: 247, G: 244, B: 238, A: 255},
		AssetServer: &assetserver.Options{
			Handler: handler,
		},
		Mac: &mac.Options{
			TitleBar:             mac.TitleBarHiddenInset(),
			WebviewIsTransparent: false,
			WindowIsTranslucent:  false,
			About: &mac.AboutInfo{
				Title:   "Handcium",
				Message: "Connect your computer to your web chats.",
			},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
}
