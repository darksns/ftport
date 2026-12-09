package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type Settings struct {
	EditorApp     string `json:"editorApp"`   // e.g. "Visual Studio Code"; empty = macOS default
	Workers       int    `json:"workers"`     // parallel transfers
	DownloadDir   string `json:"downloadDir"` // default local dir
	ShowHidden    bool   `json:"showHidden"`
	AtomicUploads bool   `json:"atomicUploads"` // upload to a temp name then rename
	// History records the versions of remote files in a git repository per
	// site (history.go); files over HistoryMaxMB or matching HistoryExclude
	// are left out.
	History        bool     `json:"history"`
	HistoryMaxMB   int      `json:"historyMaxMB"`
	HistoryExclude []string `json:"historyExclude"`
}

func settingsFile() string { return filepath.Join(DataDir(), "settings.json") }

func LoadSettings() Settings {
	def := filepath.Join(os.Getenv("HOME"), "Downloads")
	// a copy of the default excludes: Unmarshal decodes a saved list into
	// the slice it finds, which would overwrite the shared defaults
	s := Settings{Workers: 3, DownloadDir: def, ShowHidden: true, AtomicUploads: true,
		History: true, HistoryMaxMB: 5, HistoryExclude: slices.Clone(DefaultHistoryExcludes)}
	if data, err := os.ReadFile(settingsFile()); err == nil {
		json.Unmarshal(data, &s)
	}
	if d := ExpandHome(strings.TrimSpace(s.DownloadDir)); d == "" || !filepath.IsAbs(d) {
		// an empty or relative folder would make every download fail (or
		// land wherever the app runs, "/")
		s.DownloadDir = def
	}
	if s.Workers < 1 {
		s.Workers = 1
	}
	if s.HistoryExclude == nil {
		s.HistoryExclude = []string{}
	}
	return s
}

func SaveSettings(s Settings) error {
	os.MkdirAll(DataDir(), 0o700)
	data, _ := json.MarshalIndent(s, "", "  ")
	return os.WriteFile(settingsFile(), data, 0o600)
}
