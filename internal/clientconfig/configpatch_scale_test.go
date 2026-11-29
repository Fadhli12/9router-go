package clientconfig

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	toml "github.com/pelletier/go-toml/v2"
)

// buildLarge returns a sample of about target bytes for one format, with the
// edited key last so the splice lands at the end of the document.
func buildLarge(format Format, target int) ([]byte, Edit) {
	var b strings.Builder
	switch format {
	case FormatJSONC:
		b.WriteString("{\n")
		for i := 0; b.Len() < target; i++ {
			fmt.Fprintf(&b, "  \"k%d\": \"v%d\",\n", i, i)
		}
		b.WriteString("  \"base_url\": \"https://old/v1\"\n}\n")
		return []byte(b.String()), Edit{KeyPath: []string{"base_url"}, Value: "http://new/v1"}
	case FormatTOML:
		b.WriteString("[t]\n")
		for i := 0; b.Len() < target; i++ {
			fmt.Fprintf(&b, "k%d = \"v%d\"\n", i, i)
		}
		b.WriteString("base_url = \"https://old/v1\"\n")
		return []byte(b.String()), Edit{KeyPath: []string{"t", "base_url"}, Value: "http://new/v1"}
	default:
		for i := 0; b.Len() < target; i++ {
			fmt.Fprintf(&b, "k%d: \"v%d\"\n", i, i)
		}
		b.WriteString("base_url: \"https://old/v1\"\n")
		return []byte(b.String()), Edit{KeyPath: []string{"base_url"}, Value: "http://new/v1"}
	}
}

// TestPatchScalesLinearly measures executed statements through the complete Patch
// operation, including the YAML parser. Coverage counters are independent of GC
// pauses and scheduler load, unlike the former sequential ns/op measurements.
// Four times the input should require roughly four times the work, not sixteen.
// Keep the original sizes and 8x ceiling; count loop bodies, not allocations,
// so an allocation-free quadratic scan also fails this gate.
//
// Mutation proof: inserting pairwise key comparisons in yamlDescend before its
// lookup made this exact YAML Patch count 100103467 and 1114262613 statements
// (11.13x), failing the unchanged 8x ceiling. Removing that mutation passed the
// full package under -race. The child instruments both this package and yaml/v3;
// it still replaces the final base_url at 128 KiB and 512 KiB and checks every
// output byte. This is a work-growth gate, not a wall-clock performance budget;
// work hidden inside uninstrumented standard-library calls is not counted.
func TestPatchScalesLinearly(t *testing.T) {
	const sampleEnv = "CLIENTCONFIG_SCALE_SAMPLE"
	if sample := os.Getenv(sampleEnv); sample != "" {
		parts := strings.Split(sample, ":")
		if len(parts) != 2 {
			t.Fatal("invalid scaling sample")
		}
		format, err := strconv.Atoi(parts[0])
		if err != nil {
			t.Fatal(err)
		}
		size, err := strconv.Atoi(parts[1])
		if err != nil {
			t.Fatal(err)
		}
		src, edit := buildLarge(Format(format), size)
		out, err := Patch(src, Format(format), []Edit{edit})
		if err != nil {
			t.Fatal(err)
		}
		want := bytes.Replace(src, []byte("https://old/v1"), []byte(edit.Value), 1)
		if !bytes.Equal(out, want) {
			t.Fatal("Patch did not replace only the final URL")
		}
		return
	}

	for _, format := range []Format{FormatJSONC, FormatYAML} {
		t.Run(format.String(), func(t *testing.T) {
			small := patchStatementCount(t, format, 128<<10)
			large := patchStatementCount(t, format, 512<<10)
			ratio := float64(large) / float64(small)
			t.Logf("WORK %s small=%d large=%d ratio=%.2f limit=8", format, small, large, ratio)
			if small == 0 || ratio > 8 {
				t.Fatalf("executed-statement ratio %.2f exceeds 8x budget (small=%d large=%d)", ratio, small, large)
			}
		})
	}
}

func patchStatementCount(t *testing.T, format Format, size int) uint64 {
	t.Helper()
	profile := filepath.Join(t.TempDir(), "coverage.out")
	cmd := exec.Command("go", "test", ".", "-run=^TestPatchScalesLinearly$", "-count=1",
		"-covermode=count", "-coverpkg=9router/proxy/internal/clientconfig,go.yaml.in/yaml/v3", "-coverprofile="+profile)
	cmd.Env = append(os.Environ(), fmt.Sprintf("CLIENTCONFIG_SCALE_SAMPLE=%d:%d", format, size))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("instrumented Patch: %v\n%s", err, out)
	}
	data, err := os.ReadFile(profile)
	if err != nil {
		t.Fatal(err)
	}
	var total uint64
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n")[1:] {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			t.Fatalf("invalid coverage row: %q", line)
		}
		statements, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		count, err := strconv.ParseUint(fields[2], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		total += statements * count
	}
	return total
}

// TestPatchTOMLAddsNoPass pins the TOML fix as a ratio, because the absolute
// number belongs to a dependency.
//
// go-toml's duplicate detection is O(n²) in the keys of one table: 64 KB of
// keys parses in 25 ms, 512 KB in 1.0 s. Patch has to run that parser — it is
// the only layer that rejects a duplicate key — so no amount of work here makes
// a 512 KB TOML patch linear, and a wall-clock budget at that size would be
// asserting a property of someone else's code.
//
// What Patch controls is how many times it pays. It used to pay twice, once on
// the input and again on the output, which is the 2.0x this test measured
// before the fix. The output check is now the linear unstable scan plus a
// read-back of the edited key. On an idle core the ratio is ~1.05–1.15x; under
// concurrent test execution on busy 2-vCPU CI runners with GC variance, it
// reaches up to ~1.60x. A budget of 1.80x leaves sufficient headroom for runner
// scheduling jitter while deterministically catching any regression back to the
// two-pass 2.0x+ behavior.
func TestPatchTOMLAddsNoPass(t *testing.T) {
	if testing.Short() {
		t.Skip("256 KB sample is the point of this test; -short skips it")
	}
	const target = 256 << 10
	const maxRatio = 1.80
	src, edit := buildLarge(FormatTOML, target)
	if len(src) < target {
		t.Fatalf("sample is only %d bytes", len(src))
	}

	// Warm the first call so allocator bootstrap does not penalize whichever side
	// runs first.
	var warm any
	_ = toml.Unmarshal(src, &warm)
	_, _ = Patch(src, FormatTOML, []Edit{edit})

	// Interleave: a gate measured before a patch measured after can differ by
	// whatever else started on the machine in between.
	var gate, patch time.Duration
	for range 3 {
		begin := time.Now()
		var scratch any
		if err := toml.Unmarshal(src, &scratch); err != nil {
			t.Fatalf("gate: %v", err)
		}
		gate += time.Since(begin)

		begin = time.Now()
		if _, err := Patch(src, FormatTOML, []Edit{edit}); err != nil {
			t.Fatalf("Patch() error = %v", err)
		}
		patch += time.Since(begin)
	}

	ratio := float64(patch) / float64(gate)
	if ratio > maxRatio {
		t.Fatalf("Patch/gate = %.2fx on a %d byte file, budget %.2fx — Patch is paying the quadratic strict parse more than once", ratio, len(src), maxRatio)
	}
}
