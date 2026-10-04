package main

import "github.com/semper-aviation/localaws/internal/tui"

func runTUI(baseURL string) error {
	return tui.Run(baseURL)
}
