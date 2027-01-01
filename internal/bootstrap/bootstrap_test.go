package bootstrap

import (
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/liqgen"
)

func setup(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	oldState, oldConfig, oldPublic := config.StateDir, config.ConfigDir, config.PublicURL
	config.StateDir = dir
	config.ConfigDir = dir
	config.PublicURL = "https://radio.example.com"
	t.Cleanup(func() {
		config.StateDir, config.ConfigDir, config.PublicURL = oldState, oldConfig, oldPublic
	})
	return dir
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()
	fn()
	_ = w.Close()
	out, _ := io.ReadAll(r)
	_ = r.Close()
	return string(out)
}

func parseIcecastAuth(t *testing.T, path string) (hostname, source, admin string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Hostname       string `xml:"hostname"`
		Authentication struct {
			SourcePassword string `xml:"source-password"`
			AdminPassword  string `xml:"admin-password"`
		} `xml:"authentication"`
	}
	if err := xml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("icecast.xml is not well-formed: %v", err)
	}
	return doc.Hostname, doc.Authentication.SourcePassword, doc.Authentication.AdminPassword
}

func TestIcecastFileIsPrivateAndCarriesMountDefaults(t *testing.T) {
	dir := setup(t)
	t.Setenv("ICECAST_SOURCE_PASSWORD", "sourcepw")
	t.Setenv("ICECAST_ADMIN_PASSWORD", "adminpw")
	made, err := Ensure(false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(made, ",") != "icecast.xml,stations.json,spica.liq" {
		t.Fatalf("made=%v", made)
	}
	info, err := os.Stat(filepath.Join(dir, "icecast.xml"))
	if err != nil {
		t.Fatal(err)
	}
	perm := info.Mode().Perm()
	if perm&0o007 != 0 || perm&0o040 == 0 {
		t.Fatalf("icecast.xml mode=%v", perm)
	}
	text, _ := os.ReadFile(filepath.Join(dir, "icecast.xml"))
	s := string(text)
	for _, want := range []string{"<charset>UTF-8</charset>", "Access-Control-Allow-Origin", "Icy-MetaData", "<hostname>radio.example.com</hostname>", "<source-password>sourcepw</source-password>", "<admin-password>adminpw</admin-password>"} {
		if !strings.Contains(s, want) {
			t.Errorf("icecast.xml missing %q", want)
		}
	}
	if missing := MissingMountDefaults(filepath.Join(dir, "icecast.xml")); len(missing) != 0 {
		t.Fatalf("unexpected missing defaults: %v", missing)
	}
	starter, _ := os.ReadFile(filepath.Join(dir, "stations.json"))
	wantStarter := `{
  "stations": [
    {
      "id": "main",
      "name": "Everything",
      "include_genres": [],
      "exclude_genres": [],
      "include_artists": [],
      "exclude_artists": [],
      "pick_mode": "topk",
      "pick_k": 16,
      "pick_temperature": 0.5,
      "always_pick": true,
      "penalize_artist": true,
      "year_from": null,
      "year_to": null
    }
  ]
}
`
	if string(starter) != wantStarter {
		t.Errorf("starter stations differ:\n%s", starter)
	}
	script, _ := os.ReadFile(filepath.Join(dir, "spica.liq"))
	if !strings.Contains(string(script), `password="sourcepw"`) {
		t.Errorf("spica.liq did not pick up source password")
	}
	scriptInfo, err := os.Stat(filepath.Join(dir, "spica.liq"))
	if err != nil {
		t.Fatal(err)
	}
	if scriptInfo.Mode().Perm()&0o077 != 0 {
		t.Errorf("spica.liq mode=%v", scriptInfo.Mode().Perm())
	}
}

func TestStartupWarnsWhenIcecastLacksMountDefaults(t *testing.T) {
	dir := setup(t)
	t.Setenv("ICECAST_SOURCE_PASSWORD", "x")
	t.Setenv("ICECAST_ADMIN_PASSWORD", "y")
	if err := os.WriteFile(filepath.Join(dir, "icecast.xml"),
		[]byte("<icecast><authentication><source-password>x</source-password></authentication></icecast>"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() {
		if _, err := Ensure(true); err != nil {
			t.Fatal(err)
		}
	})
	for _, want := range []string{"UTF-8 metadata charset", "CORS headers", "deploy/README.md"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestFreshInstallDoesNotWarn(t *testing.T) {
	setup(t)
	t.Setenv("ICECAST_SOURCE_PASSWORD", "x")
	t.Setenv("ICECAST_ADMIN_PASSWORD", "y")
	out := captureStdout(t, func() {
		if _, err := Ensure(true); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(out, "deploy/README.md") {
		t.Errorf("fresh install warned: %s", out)
	}
	if strings.Contains(out, "generated an Icecast source password") {
		t.Errorf("env password should not be printed as generated: %s", out)
	}
}

func TestGeneratedPasswordIsPrintedAndReused(t *testing.T) {
	dir := setup(t)
	t.Setenv("ICECAST_SOURCE_PASSWORD", "")
	t.Setenv("ICECAST_ADMIN_PASSWORD", "")
	out := captureStdout(t, func() {
		if _, err := Ensure(true); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "generated an Icecast source password") {
		t.Fatalf("missing generated warning: %s", out)
	}
	ice, _ := os.ReadFile(filepath.Join(dir, "icecast.xml"))
	liq, _ := os.ReadFile(filepath.Join(dir, "spica.liq"))
	_, pw, _ := parseIcecastAuth(t, filepath.Join(dir, "icecast.xml"))
	if len(pw) != 32 {
		t.Fatalf("generated password %q", pw)
	}
	if !strings.Contains(string(liq), `password="`+pw+`"`) {
		t.Fatalf("generated script does not reuse icecast password")
	}
	// Running again must not touch existing files.
	before := string(ice)
	made, err := Ensure(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(made) != 0 {
		t.Fatalf("made=%v", made)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "icecast.xml"))
	if string(after) != before {
		t.Fatalf("existing icecast.xml was rewritten")
	}
}

func TestGeneratedScriptIsUpgradedWhenControlHandlerMissing(t *testing.T) {
	dir := setup(t)
	t.Setenv("ICECAST_SOURCE_PASSWORD", "x")
	t.Setenv("ICECAST_ADMIN_PASSWORD", "y")
	if _, err := Ensure(false); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "spica.liq")
	if err := os.WriteFile(script, []byte("# Generated by `spica liqgen` from stations.json — do not edit.\nq_main = request.queue()\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	made, err := Ensure(false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(made, ",") != "spica.liq" {
		t.Fatalf("made=%v", made)
	}
	data, _ := os.ReadFile(script)
	if !strings.Contains(string(data), "mixer_boot =") || !strings.Contains(string(data), "ctl_main") {
		t.Fatalf("script not upgraded:\n%s", data)
	}
	made, err = Ensure(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(made) != 0 {
		t.Fatalf("upgraded script rewritten again: %v", made)
	}
}

func TestConcurrentEnsureCreatesFirstRunOnce(t *testing.T) {
	setup(t)
	t.Setenv("ICECAST_SOURCE_PASSWORD", "")
	t.Setenv("ICECAST_ADMIN_PASSWORD", "")

	const workers = 8
	var wg sync.WaitGroup
	results := make(chan []string, workers)
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			made, err := Ensure(false)
			results <- made
			errs <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var created [][]string
	for made := range results {
		if len(made) > 0 {
			created = append(created, made)
		}
	}
	if len(created) != 1 {
		t.Fatalf("first-run file sets = %v, want exactly one writer", created)
	}
	sort.Strings(created[0])
	if strings.Join(created[0], ",") != "icecast.xml,spica.liq,stations.json" {
		t.Fatalf("first-run files = %v", created[0])
	}
}

func TestIcecastEscapesSpecialCharsAndScriptMatches(t *testing.T) {
	dir := setup(t)
	config.PublicURL = `https://radio&<x>.example.com`
	source := `p&ss<word>"'\`
	admin := `adm&in<`
	t.Setenv("ICECAST_SOURCE_PASSWORD", source)
	t.Setenv("ICECAST_ADMIN_PASSWORD", admin)
	if _, err := Ensure(false); err != nil {
		t.Fatal(err)
	}
	icePath := filepath.Join(dir, "icecast.xml")
	host, gotSource, gotAdmin := parseIcecastAuth(t, icePath)
	if host != `radio&<x>.example.com` {
		t.Fatalf("hostname = %q", host)
	}
	if gotSource != source {
		t.Fatalf("source password = %q, want %q", gotSource, source)
	}
	if gotAdmin != admin {
		t.Fatalf("admin password = %q, want %q", gotAdmin, admin)
	}
	raw, _ := os.ReadFile(icePath)
	for _, unescaped := range []string{"<x>", "{source_password}", "{admin_password}"} {
		if strings.Contains(string(raw), unescaped) {
			t.Errorf("icecast.xml still contains unescaped %q", unescaped)
		}
	}
	script, _ := os.ReadFile(filepath.Join(dir, "spica.liq"))
	if !strings.Contains(string(script), "password="+liqgen.Quoted(source)) {
		t.Errorf("spica.liq password does not match escaped icecast password:\n%s", script)
	}
}

func TestPlaceholderIcecastPasswordsAreGenerated(t *testing.T) {
	dir := setup(t)
	t.Setenv("ICECAST_SOURCE_PASSWORD", "CHANGE ME")
	t.Setenv("ICECAST_ADMIN_PASSWORD", "changeme")
	out := captureStdout(t, func() {
		if _, err := Ensure(true); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "generated an Icecast source password") {
		t.Fatalf("placeholder source password was not replaced: %s", out)
	}
	_, source, admin := parseIcecastAuth(t, filepath.Join(dir, "icecast.xml"))
	if source == "CHANGE ME" || admin == "changeme" || len(source) != 32 || len(admin) != 32 {
		t.Fatalf("placeholder passwords left in place: source=%q admin=%q", source, admin)
	}
	script, _ := os.ReadFile(filepath.Join(dir, "spica.liq"))
	if !strings.Contains(string(script), `password="`+source+`"`) {
		t.Fatalf("spica.liq did not use the generated source password")
	}
}

func TestMalformedExistingIcecastConfigFailsClosed(t *testing.T) {
	dir := setup(t)
	t.Setenv("ICECAST_SOURCE_PASSWORD", "")
	t.Setenv("ICECAST_ADMIN_PASSWORD", "adminpw")
	if err := os.WriteFile(filepath.Join(dir, "icecast.xml"), []byte("<icecast><broken"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := Ensure(false); err == nil {
		t.Fatal("Ensure wrote a script with an unreadable source password")
	}
	if _, err := os.Stat(filepath.Join(dir, "spica.liq")); !os.IsNotExist(err) {
		t.Fatalf("script written despite failed password resolution: %v", err)
	}
}

func TestExistingIcecastPasswordParsedForScript(t *testing.T) {
	dir := setup(t)
	t.Setenv("ICECAST_SOURCE_PASSWORD", "")
	t.Setenv("ICECAST_ADMIN_PASSWORD", "adminpw")
	icePath := filepath.Join(dir, "icecast.xml")
	if err := os.WriteFile(icePath,
		[]byte(`<?xml version="1.0"?><icecast><authentication><source-password>a&amp;b&lt;c&gt;&quot;&apos;</source-password></authentication></icecast>`),
		0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Ensure(false); err != nil {
		t.Fatal(err)
	}
	script, _ := os.ReadFile(filepath.Join(dir, "spica.liq"))
	want := `a&b<c>"'`
	if !strings.Contains(string(script), "password="+liqgen.Quoted(want)) {
		t.Errorf("spica.liq did not reuse decoded password %q:\n%s", want, script)
	}
}

func TestGeneratedScriptIsUpgradedAcrossControlVersions(t *testing.T) {
	dir := setup(t)
	t.Setenv("ICECAST_SOURCE_PASSWORD", "x")
	t.Setenv("ICECAST_ADMIN_PASSWORD", "y")
	if _, err := Ensure(false); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "spica.liq")
	old := "# Generated by `spica liqgen` from stations.json — do not edit.\n" +
		"mixer_boot = \"boot\"\n" +
		"q_main.set_queue([])\nq_main.skip()\nignore(q_main.push(request.create(auri)))\n"
	if err := os.WriteFile(script, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	made, err := Ensure(false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(made, ",") != "spica.liq" {
		t.Fatalf("old control script was not regenerated: made=%v", made)
	}
	data, _ := os.ReadFile(script)
	if !strings.Contains(string(data), "spica-liqgen-version:") {
		t.Fatalf("regenerated script missing version marker")
	}
}
