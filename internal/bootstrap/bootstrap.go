// Package bootstrap writes the config a fresh install needs and nothing else:
// icecast.xml, stations.json, and spica.liq, created when missing and never
// touching a file that already exists.
package bootstrap

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/auth"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/liqgen"
)

// IcecastXML is the template for a fresh Icecast configuration.
const IcecastXML = `<?xml version="1.0" encoding="UTF-8"?>
<icecast>
    <location>{location}</location>
    <admin>{admin}</admin>
    <hostname>{hostname}</hostname>

    <limits>
        <clients>25</clients>
        <sources>40</sources>
        <queue-size>524288</queue-size>
        <client-timeout>30</client-timeout>
        <header-timeout>15</header-timeout>
        <source-timeout>10</source-timeout>
        <burst-size>65536</burst-size>
    </limits>

    <authentication>
        <source-password>{source_password}</source-password>
        <relay-password>{source_password}</relay-password>
        <admin-user>admin</admin-user>
        <admin-password>{admin_password}</admin-password>
    </authentication>

    <listen-socket>
        <port>8000</port>
    </listen-socket>

    <paths>
        <logdir>/tmp</logdir>
        <webroot>/usr/share/icecast/web</webroot>
        <adminroot>/usr/share/icecast/admin</adminroot>
    </paths>

    <logging>
        <accesslog>access.log</accesslog>
        <errorlog>error.log</errorlog>
        <loglevel>3</loglevel>
    </logging>

    <!-- Metadata is UTF-8 end to end. Without this Icecast converts a source's
         UTF-8 metadata to Latin-1 (its default for non-Ogg mounts), and every
         character outside Latin-1 becomes "*" in the title a player displays. -->
    <mount type="default">
        <charset>UTF-8</charset>
    </mount>

    <!-- Browser players that demux ICY themselves (icecast-metadata-player and
         friends) need to send Icy-MetaData and read the icy-* response headers.
         The streams are public by design; this does not open the admin pages. -->
    <http-headers>
        <header name="Access-Control-Allow-Origin" value="*" />
        <header name="Access-Control-Allow-Headers" value="Icy-MetaData, Range" />
        <header name="Access-Control-Expose-Headers" value="icy-metaint, icy-br, icy-description, icy-genre, icy-name, icy-url, icy-pub, ice-audio-info, content-type, content-length" />
    </http-headers>
</icecast>
`

// MissingMountDefaults reports the global blocks a current icecast.xml needs,
// without touching the file.
func MissingMountDefaults(path string) []string {
	text, err := os.ReadFile(path)
	if err != nil {
		return []string{}
	}
	content := string(text)
	missing := make([]string, 0)
	if !strings.Contains(content, "<charset>") {
		missing = append(missing, "UTF-8 metadata charset")
	}
	if !strings.Contains(content, "<http-headers>") {
		missing = append(missing, "CORS headers")
	}
	return missing
}

type starterStation struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	IncludeGenres   []string `json:"include_genres"`
	ExcludeGenres   []string `json:"exclude_genres"`
	IncludeArtists  []string `json:"include_artists"`
	ExcludeArtists  []string `json:"exclude_artists"`
	PickMode        string   `json:"pick_mode"`
	PickK           int      `json:"pick_k"`
	PickTemperature float64  `json:"pick_temperature"`
	AlwaysPick      bool     `json:"always_pick"`
	PenalizeArtist  bool     `json:"penalize_artist"`
	YearFrom        *int     `json:"year_from"`
	YearTo          *int     `json:"year_to"`
}

// StarterStations is the JSON document written for a fresh stations.json.
func StarterStations() []byte {
	doc := struct {
		Stations []starterStation `json:"stations"`
	}{
		Stations: []starterStation{{
			ID:              "main",
			Name:            "Everything",
			IncludeGenres:   []string{},
			ExcludeGenres:   []string{},
			IncludeArtists:  []string{},
			ExcludeArtists:  []string{},
			PickMode:        "topk",
			PickK:           config.DefaultPickK,
			PickTemperature: config.DefaultPickTemperature,
			AlwaysPick:      true,
			PenalizeArtist:  true,
		}},
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		// The starter document is static and always marshalable.
		panic(err)
	}
	return append(data, '\n')
}

func envTrimmed(name, def string) string {
	value := os.Getenv(name)
	if value == "" {
		value = def
	}
	return strings.TrimSpace(value)
}

func tokenHex() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(raw[:])
}

func xmlEscape(value string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(value))
	return b.String()
}

func publicHostname(publicURL string) string {
	parsed, err := url.Parse(publicURL)
	if err == nil && parsed != nil {
		if host := parsed.Hostname(); host != "" {
			return host
		}
	}
	return "localhost"
}

// Ensure creates the missing pieces of a first install and returns what it wrote.
// Picker and worker can start together, so a state-dir lock serializes first-run
// creation across processes and ensures only one sender generates and writes the
// matching icecast.xml/spica.liq passwords.
func Ensure(verbose bool) ([]string, error) {
	if err := config.EnsureDirs(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(config.ConfigDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(config.StateDir, 0o755); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(config.StateDir, ".bootstrap.lock")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	return ensureLocked(verbose)
}

func ensureLocked(verbose bool) ([]string, error) {
	made := make([]string, 0)

	icecast := filepath.Join(config.ConfigDir, "icecast.xml")
	if _, err := os.Stat(icecast); os.IsNotExist(err) {
		sourcePassword := envTrimmed("ICECAST_SOURCE_PASSWORD", "")
		if config.IsPlaceholderPassword(sourcePassword) {
			sourcePassword = tokenHex()
		}
		adminPassword := envTrimmed("ICECAST_ADMIN_PASSWORD", "")
		if config.IsPlaceholderPassword(adminPassword) {
			adminPassword = tokenHex()
		}
		text := strings.NewReplacer(
			"{location}", "Spica",
			"{admin}", "admin@example.com",
			"{hostname}", xmlEscape(publicHostname(config.PublicURL)),
			"{source_password}", xmlEscape(sourcePassword),
			"{admin_password}", xmlEscape(adminPassword),
		).Replace(IcecastXML)
		mode := os.FileMode(0o640)
		if err := atomic.Write(icecast, text, &mode); err != nil {
			return nil, err
		}
		made = append(made, "icecast.xml")
		if verbose && config.IsPlaceholderPassword(envTrimmed("ICECAST_SOURCE_PASSWORD", "")) {
			fmt.Printf(
				"spica: generated an Icecast source password — set "+
					"ICECAST_SOURCE_PASSWORD=%s in your .env and restart,\n"+
					"       or keep it here and give the mixer the same value.\n",
				sourcePassword,
			)
		}
	} else if err != nil {
		return nil, err
	}

	if verbose {
		missing := MissingMountDefaults(icecast)
		if len(missing) > 0 {
			fmt.Printf(
				"spica: config/%s is missing %s. "+
					"An existing install needs the one-time edit in deploy/README.md; "+
					"until Icecast is restarted with it, non-Latin-1 titles are mangled "+
					"and browser ICY players may fail.\n",
				filepath.Base(icecast), strings.Join(missing, ", "),
			)
		}
	}

	stations := filepath.Join(config.ConfigDir, "stations.json")
	if _, err := os.Stat(stations); os.IsNotExist(err) {
		if err := atomic.WriteBytes(stations, StarterStations(), nil); err != nil {
			return nil, err
		}
		made = append(made, "stations.json")
	} else if err != nil {
		return nil, err
	}

	script := filepath.Join(config.ConfigDir, "spica.liq")
	if _, err := os.Stat(script); os.IsNotExist(err) {
		password, err := config.IcecastSourcePassword()
		if err != nil {
			return nil, err
		}
		loaded, err := config.LoadStations(stations)
		if err != nil {
			return nil, err
		}
		mode := os.FileMode(0o600)
		if err := atomic.Write(script, liqgen.Render(loaded, password), &mode); err != nil {
			return nil, err
		}
		made = append(made, "spica.liq")
	} else if err != nil {
		return nil, err
	} else if data, readErr := os.ReadFile(script); readErr == nil &&
		strings.HasPrefix(string(data), "# Generated by `spica liqgen`") &&
		!strings.Contains(string(data), fmt.Sprintf("# spica-liqgen-version: %d", liqgen.ScriptVersion)) {
		password, err := config.IcecastSourcePassword()
		if err != nil {
			return nil, err
		}
		loaded, err := config.LoadStations(stations)
		if err != nil {
			return nil, err
		}
		mode := os.FileMode(0o600)
		if err := atomic.Write(script, liqgen.Render(loaded, password), &mode); err != nil {
			return nil, err
		}
		made = append(made, "spica.liq")
	}

	if len(made) > 0 && verbose {
		fmt.Printf("spica: first-run setup wrote %s in %s\n",
			strings.Join(made, ", "), config.ConfigDir)
	}

	hasAdmin, err := auth.HasAdmin()
	if err != nil {
		return nil, err
	}
	if !hasAdmin {
		token, err := auth.EnsureSetupToken()
		if err != nil {
			return nil, err
		}
		if verbose {
			fmt.Printf("spica: first-run setup token: %s\n"+
				"       enter it at /admin/login to create the admin account\n", token)
		}
	}
	return made, nil
}
