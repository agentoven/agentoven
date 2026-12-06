package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVersionComesFromTheEnvironmentThenTheBuild(t *testing.T) {
	defer func(v string) { BuildVersion = v }(BuildVersion)

	t.Setenv("AGENTOVEN_VERSION", "")
	BuildVersion = "v0.10.0"
	if got := Load().Version; got != "0.10.0" {
		t.Fatalf("built as v0.10.0, reports %q", got)
	}
	t.Setenv("AGENTOVEN_VERSION", "1.2.3")
	if got := Load().Version; got != "1.2.3" {
		t.Fatalf("AGENTOVEN_VERSION=1.2.3, reports %q", got)
	}
	t.Setenv("AGENTOVEN_VERSION", "")
	BuildVersion = ""
	if got := Load().Version; got == "0.5.1" || got == "" {
		t.Fatalf("a plain build reports %q, not a made-up version", got)
	}
}

func TestTheJournalIsKeptInTheDataFolder(t *testing.T) {
	home, data := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENTOVEN_JOURNAL_DIR", "")

	t.Setenv("AGENTOVEN_DATA_DIR", data)
	if got := JournalDir(); got != filepath.Join(data, "journal") {
		t.Fatalf("with a data folder the journal is %q", got)
	}
	t.Setenv("AGENTOVEN_JOURNAL_DIR", "/elsewhere")
	if got := JournalDir(); got != "/elsewhere" {
		t.Fatalf("AGENTOVEN_JOURNAL_DIR is not used: %q", got)
	}
	t.Setenv("AGENTOVEN_JOURNAL_DIR", "")
	t.Setenv("AGENTOVEN_DATA_DIR", "")
	if got := JournalDir(); got != filepath.Join(home, ".agentoven", "journal") {
		t.Fatalf("without a data folder the journal is %q (it was ~/.agentoven/journal)", got)
	}
}

func TestTheOldJournalFolderIsNamedOnlyWhenItWouldBeMissed(t *testing.T) {
	home, data := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENTOVEN_JOURNAL_DIR", "")
	t.Setenv("AGENTOVEN_DATA_DIR", data)

	if got := LegacyJournalDir(); got != "" {
		t.Fatalf("no old folder, but %q", got)
	}
	legacy := filepath.Join(home, ".agentoven", "journal")
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := LegacyJournalDir(); got != legacy {
		t.Fatalf("the old folder is not named: %q", got)
	}
	if err := os.MkdirAll(filepath.Join(data, "journal"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := LegacyJournalDir(); got != "" {
		t.Fatalf("the new folder is in use, but %q is named", got)
	}
}
