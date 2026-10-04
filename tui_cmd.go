package main

import "github.com/semper-aviation/localaws/internal/tui"

func runTUI(baseURL, dataDir string) error {
	return tui.Run(baseURL, dataDir)
}
