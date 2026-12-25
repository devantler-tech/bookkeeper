package main

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestEveryModuleHasALicenseNotice fails when Bookkeeper gains a third-party module without its
// license in kodata/licenses, which ships in the image.
func TestEveryModuleHasALicenseNotice(t *testing.T) {
	t.Parallel()

	const format = "{{with .Module}}{{if not .Main}}{{.Path}}{{end}}{{end}}"

	command := exec.CommandContext(t.Context(), "go", "list", "-deps", "-f", format, ".")

	output, err := command.Output()
	if err != nil {
		t.Fatalf("list the modules in the program: %v", err)
	}

	requireNotice(t, "GO-LICENSE")

	for _, module := range slices.Compact(slices.Sorted(strings.FieldsSeq(string(output)))) {
		requireNotice(t, filepath.Join(filepath.FromSlash(module), "LICENSE*"))
	}
}

func requireNotice(t *testing.T, notice string) {
	t.Helper()

	pattern := filepath.Join("kodata", "licenses", notice)

	files, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatalf("look for %s: %v", pattern, err)
	}

	if len(files) == 0 {
		t.Errorf("no license notice: add %s", pattern)
	}
}

// TestTheImageShipsTheProgramsOwnLicense keeps the copy in kodata equal to LICENSE. It has to be a
// file: ko refuses a link that leads out of kodata, and that only shows when a release is published.
func TestTheImageShipsTheProgramsOwnLicense(t *testing.T) {
	t.Parallel()

	err := filepath.WalkDir("kodata", func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type()&fs.ModeSymlink != 0 {
			t.Errorf("%s is a link, so ko cannot publish the image: use a copy", path)
		}

		return err
	})
	if err != nil {
		t.Fatalf("read kodata: %v", err)
	}

	shipped, err := os.ReadFile(filepath.Join("kodata", "licenses", "LICENSE"))
	if err != nil {
		t.Fatalf("read the shipped license: %v", err)
	}

	own, err := os.ReadFile("LICENSE")
	if err != nil || !bytes.Equal(own, shipped) {
		t.Errorf("kodata/licenses/LICENSE must be a copy of LICENSE (%v)", err)
	}
}
