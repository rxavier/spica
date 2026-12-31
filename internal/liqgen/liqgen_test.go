package liqgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rxavier/spica/internal/config"
)

func withConfig(t *testing.T, fn func()) {
	t.Helper()
	oldRate, oldHost, oldPort, oldPublic := config.StreamRate, config.IcecastOutputHost, config.IcecastOutputPort, config.PublicURL
	t.Cleanup(func() {
		config.StreamRate, config.IcecastOutputHost, config.IcecastOutputPort, config.PublicURL = oldRate, oldHost, oldPort, oldPublic
	})
	fn()
}

func TestRenderMatchesPythonGolden(t *testing.T) {
	withConfig(t, func() {
		config.StreamRate = 44100
		config.IcecastOutputHost = "icecast"
		config.IcecastOutputPort = 8000
		config.PublicURL = ""
		oldState, oldConfig := config.StateDir, config.ConfigDir
		config.StateDir, config.ConfigDir = "state", "config"
		t.Cleanup(func() { config.StateDir, config.ConfigDir = oldState, oldConfig })

		stations := []*config.Station{
			{
				ID:        "example",
				Name:      `A "quoted" #{name} \ x`,
				Tagline:   "",
				Tags:      []string{"indie", "post-punk"},
				StreamSet: []string{"mp3", "opus"},
			},
			{
				ID:      "jazz",
				Name:    "Late Night Jazz",
				Tagline: "Slow and warm",
			},
		}
		got := Render(stations, "secret")
		want, err := os.ReadFile(filepath.Join("testdata", "sample.liq"))
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Errorf("rendered script differs from Python golden")
			// Show the first differing line for a compact failure.
			gl := strings.Split(got, "\n")
			wl := strings.Split(string(want), "\n")
			for i := 0; i < len(gl) || i < len(wl); i++ {
				var g, w string
				if i < len(gl) {
					g = gl[i]
				}
				if i < len(wl) {
					w = wl[i]
				}
				if g != w {
					t.Fatalf("line %d:\n go: %q\n py: %q", i+1, g, w)
				}
			}
		}
	})
}

func TestQuotedEscaping(t *testing.T) {
	cases := map[string]string{
		`plain`:               `"plain"`,
		`A "quote"`:           `"A \"quote\""`,
		`C:\music`:            `"C:\\music"`,
		"line1\nline2":        `"line1\nline2"`,
		"costs #{1 + 1}":      `("costs " ^ "#" ^ "{" ^ "1 + 1}")`,
		"a#{b}#{c}":           `("a" ^ "#" ^ "{" ^ "b}" ^ "#" ^ "{" ^ "c}")`,
		"cr\rremoved":         `"crremoved"`,
		`"#{x}"`:              `("\"" ^ "#" ^ "{" ^ "x}\"")`,
		`C:\` + "#{x}":        `("C:\\" ^ "#" ^ "{" ^ "x}")`,
		" quote #{and} \"x\"": `(" quote " ^ "#" ^ "{" ^ "and} \"x\"")`,
	}
	for input, want := range cases {
		got := Quoted(input)
		if got != want {
			t.Errorf("Quoted(%q) = %q, want %q", input, got, want)
		}
		if strings.Contains(got, "#{") {
			t.Errorf("Quoted(%q) still emits an interpolation opener: %q", input, got)
		}
	}
}

func TestOutputsAndPathsEscapeUntrustedValues(t *testing.T) {
	withConfig(t, func() {
		config.StreamRate = 44100
		config.IcecastOutputHost = "host\"name"
		config.IcecastOutputPort = 8000
		config.PublicURL = "https://radio.example/with\"quote"
		oldState, oldConfig := config.StateDir, config.ConfigDir
		config.StateDir, config.ConfigDir = "state\"dir", "config"
		t.Cleanup(func() { config.StateDir, config.ConfigDir = oldState, oldConfig })

		st := &config.Station{
			ID:        "example",
			Name:      "A \"name\"\nInjected := 1",
			Tagline:   "tag\"line\nnext",
			StreamSet: []string{"mp3"},
		}
		script := Render([]*config.Station{st}, "pa\"ss\\word\nnext")
		for _, want := range []string{
			`host="host\"name"`,
			`password="pa\"ss\\word\nnext"`,
			`mount="/example.mp3"`,
			`url="https://radio.example/with\"quote/s/example"`,
			`file.exists("state\"dir/queue/example.txt")`,
			`description="tag\"line\nnext"`,
		} {
			if !strings.Contains(script, want) {
				t.Errorf("script missing escaped %q:\n%s", want, script)
			}
		}
		for _, forbidden := range []string{"\nInjected :=", "tag\"line\nnext"} {
			if strings.Contains(script, forbidden) {
				t.Errorf("script contains raw newline breakout %q:\n%s", forbidden, script)
			}
		}
	})
}

func TestEncoder(t *testing.T) {
	withConfig(t, func() {
		config.StreamRate = 44100
		mp3 := Encoder("mp3")
		for _, part := range []string{`%ffmpeg(`, `format="mp3"`, `codec="libmp3lame"`, `b="192k"`, `ar=44100`, `ac=2`, `compression_level=5`} {
			if !strings.Contains(mp3, part) {
				t.Errorf("mp3 encoder missing %q: %s", part, mp3)
			}
		}
		if !strings.Contains(Encoder("flac"), "samplerate=44100") {
			t.Errorf("flac encoder: %s", Encoder("flac"))
		}
		if !strings.Contains(Encoder("opus"), "samplerate=48000") {
			t.Errorf("opus encoder: %s", Encoder("opus"))
		}
		config.StreamRate = 96000
		if !strings.Contains(Encoder("mp3"), "ar=48000") {
			t.Errorf("mp3 high rate: %s", Encoder("mp3"))
		}
		if !strings.Contains(Encoder("flac"), "samplerate=96000") {
			t.Errorf("flac high rate: %s", Encoder("flac"))
		}
	})
}

func TestOutputsGenreAndURL(t *testing.T) {
	withConfig(t, func() {
		config.PublicURL = "https://radio.example"
		config.StateDir, config.ConfigDir = "state", "config"
		st := &config.Station{ID: "example", Name: "Example", Tags: []string{"indie", "post-punk"}}
		script := Render([]*config.Station{st}, "secret")
		if !strings.Contains(script, `genre="indie, post-punk",`) {
			t.Errorf("missing genre line: %s", script)
		}
		if !strings.Contains(script, `url="https://radio.example/s/example",`) {
			t.Errorf("missing url line: %s", script)
		}
	})
}

func TestAutocueHeader(t *testing.T) {
	withConfig(t, func() {
		config.StateDir, config.ConfigDir = "state", "config"
		st := &config.Station{ID: "example", Name: "Example"}
		script := Render([]*config.Station{st}, "secret")
		for _, want := range []string{
			`settings.autocue.amplify_behavior := "ignore"`,
			"enable_autocue_metadata()",
			"settings.request.prefetch := 1",
		} {
			if !strings.Contains(script, want) {
				t.Fatalf("autocue header missing %q:\n%s", want, script)
			}
		}
		// The prefetch override must come after enable_autocue_metadata(), which
		// raises it to 2 when it is still at its default.
		if strings.Index(script, "enable_autocue_metadata()") > strings.Index(script, "settings.request.prefetch := 1") {
			t.Fatal("prefetch override must follow enable_autocue_metadata()")
		}
		if strings.Index(script, `settings.autocue.amplify_behavior := "ignore"`) >
			strings.Index(script, "enable_autocue_metadata()") {
			t.Fatal("amplify behavior must be set before enable_autocue_metadata()")
		}
	})
}

func TestScriptHasNoLibraryFallbackSource(t *testing.T) {
	withConfig(t, func() {
		config.StateDir, config.ConfigDir = "state", "config"
		st := &config.Station{ID: "example", Name: "Example"}
		script := Render([]*config.Station{st}, "secret")
		if !strings.Contains(script, "s_example = mksafe(q_example)") {
			t.Fatalf("station source is not queue-only:\n%s", script)
		}
		for _, forbidden := range []string{"playlist(", `fallback(id="src_`, "state/pools/"} {
			if strings.Contains(script, forbidden) {
				t.Fatalf("script contains %q:\n%s", forbidden, script)
			}
		}
	})
}

func TestHandoffTransitionCutsOldTrack(t *testing.T) {
	withConfig(t, func() {
		config.StateDir, config.ConfigDir = "state", "config"
		st := &config.Station{ID: "example", Name: "Example"}
		script := Render([]*config.Station{st}, "secret")
		for _, want := range []string{
			"def transition_example(a, b) =",
			`marker = list.assoc.mem("liq_handoff", b.metadata)`,
			"  if marker then\n    b.source\n  else\n    cross.simple(fade_in=3., fade_out=3.,",
			"s_example = mksafe(cross(duration=3.0, transition_example, s_example))",
		} {
			if !strings.Contains(script, want) {
				t.Fatalf("handoff transition missing %q:\n%s", want, script)
			}
		}
		if strings.Contains(script, "crossfade(duration=3.0") {
			t.Fatal("script still uses unconditional crossfade")
		}
	})
}

func TestControlHandlerUsesBootGenerationAndTokens(t *testing.T) {
	withConfig(t, func() {
		config.StateDir, config.ConfigDir = "state", "config"
		st := &config.Station{ID: "example", Name: "Example", StreamSet: []string{"mp3", "opus"}}
		script := Render([]*config.Station{st}, "secret")
		for _, want := range []string{
			`mixer_boot = "boot-" ^ string_of(time())`,
			`last_slot_example = ref("")`,
			`last_attach_example = ref("")`,
			`sid = m["liq_slot_id"]`,
			`aid = m["liq_attach_id"]`,
			`if sid != "" then last_slot_example := sid end`,
			`if aid != "" then last_attach_example := aid end`,
			`server.register(description="station control", "ctl_example", ctl_example)`,
			`q_example.set_queue([])`,
			`q_example.skip()`,
			`ignore(q_example.push(request.create(auri)))`,
			`string.contains(substring=",mp3,", amount)`,
			`server.execute("out_example_mp3.start")`,
			`server.execute("out_example_opus.start")`,
			`server.execute("out_example_mp3.stop")`,
			`ctl_example_reply("error", "stale_boot")`,
			`ctl_example_reply("error", "stale_generation")`,
		} {
			if !strings.Contains(script, want) {
				t.Errorf("control handler missing %q:\n%s", want, script)
			}
		}
		for _, want := range []string{"attach", "detach", "start_mount", "stop_mount", "clear_waiting", "enqueue", "skip", "status"} {
			if !strings.Contains(script, wantedOP(want)) {
				t.Errorf("control handler missing op %q", want)
			}
		}
	})
}

func wantedOP(op string) string { return `op == "` + op + `"` }

func TestWriteHonoursEnvAndReplaces(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "spica.liq")
	t.Setenv("SPICA_LIQ", target)
	st := &config.Station{ID: "example", Name: "Example"}
	written, err := Write([]*config.Station{st}, "source-password")
	if err != nil {
		t.Fatal(err)
	}
	if written != target {
		t.Fatalf("written=%q", written)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "source-password") {
		t.Fatalf("missing password")
	}
	if _, err := os.Stat(target + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp file left behind")
	}
}

func TestMainRefusesMissingPassword(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "spica.liq")
	t.Setenv("ICECAST_SOURCE_PASSWORD", "")
	t.Setenv("SPICA_LIQ", target)
	if code := Main(); code != 2 {
		t.Fatalf("code=%d", code)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("script should not be written")
	}
}
