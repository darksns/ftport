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

// SaveSettings writes the settings through a temporary file and a rename:
// LoadSettings (in the app or a CLI run at the same time) never reads a half
// written file, which it would take for no settings at all.
func SaveSettings(s Settings) error {
	if err := os.MkdirAll(DataDir(), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(settingsFile(), data, 0o600)
}

// writeFileAtomic replaces file with data: it is written to a temporary file
// of its own in the same folder (two writers do not share one), synced and
// renamed over file, so readers and a crash see the old or the new content,
// never a truncated one.
func writeFileAtomic(file string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(file), "."+filepath.Base(file)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, perm)
	}
	if err == nil {
		err = os.Rename(tmp, file)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}
