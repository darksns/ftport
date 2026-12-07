package core

import (
	"encoding/json"
	"os"
	"path/filepath"
)

type Settings struct {
	EditorApp     string `json:"editorApp"`   // e.g. "Visual Studio Code"; empty = macOS default
	Workers       int    `json:"workers"`     // parallel transfers
	DownloadDir   string `json:"downloadDir"` // default local dir
	ShowHidden    bool   `json:"showHidden"`
	AtomicUploads bool   `json:"atomicUploads"` // upload to a temp name then rename
}

func settingsFile() string { return filepath.Join(DataDir(), "settings.json") }

func LoadSettings() Settings {
	s := Settings{Workers: 3, DownloadDir: filepath.Join(os.Getenv("HOME"), "Downloads"), ShowHidden: true, AtomicUploads: true}
	if data, err := os.ReadFile(settingsFile()); err == nil {
		json.Unmarshal(data, &s)
	}
	if s.Workers < 1 {
		s.Workers = 1
	}
	return s
}

func SaveSettings(s Settings) error {
	os.MkdirAll(DataDir(), 0o700)
	data, _ := json.MarshalIndent(s, "", "  ")
	return os.WriteFile(settingsFile(), data, 0o600)
}
