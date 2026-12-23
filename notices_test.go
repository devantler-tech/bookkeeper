package main

import (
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
