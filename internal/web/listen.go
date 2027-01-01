package web

import (
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/presence"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/stationruntime"
)

var icyHeaders = []string{
	"icy-metaint",
	"icy-br",
	"icy-description",
	"icy-genre",
	"icy-url",
	"icy-pub",
	"ice-audio-info",
}

var corsHeaders = map[string]string{
	"Access-Control-Allow-Origin":  "*",
	"Access-Control-Allow-Methods": "GET, HEAD, OPTIONS",
	"Access-Control-Allow-Headers": "Icy-MetaData, Range",
	"Access-Control-Expose-Headers": strings.Join(
		append(append([]string{}, icyHeaders...), "icy-name", "content-type", "content-length"), ", ",
	),
}

var relayHTTPClient = &http.Client{}

func wantsICY(r *http.Request) bool {
	value := strings.ToLower(strings.TrimSpace(r.Header.Get("Icy-MetaData")))
	switch value {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

// headerText keeps a header value safe for the wire. Python had to decode the
// upstream UTF-8 bytes as Latin-1 for ASGI to write them back unchanged; Go's
// net/http writes Go strings as their raw bytes with no re-encoding, so leaving
// the value as a normal UTF-8 string preserves the upstream bytes. Only CR/LF
// are stripped so a crafted upstream cannot split headers.
func headerText(value string) string {
	value = strings.ReplaceAll(value, "\r", "")
	return strings.ReplaceAll(value, "\n", "")
}

func handleIndex(w http.ResponseWriter, r *http.Request) {
	stations, err := state.Stations()
	if err != nil {
		log.Printf("web: load stations for index: %v", err)
		http.Error(w, "could not load stations", http.StatusInternalServerError)
		return
	}
	if len(stations) == 0 {
		http.Error(w, "no stations configured", http.StatusInternalServerError)
		return
	}
	redirectTo(w, "/s/"+stations[0].ID, http.StatusSeeOther)
}

func handleStationPage(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	ctx := stationContext(st)
	base := PublicBase(r)
	now, _ := ctx["now"].(map[string]any)
	var ogDescription string
	if pyStr(now["artist"]) != "" && pyStr(now["song"]) != "" {
		ogDescription = pyStr(now["artist"]) + " — " + pyStr(now["song"])
	} else if st.Tagline != "" {
		ogDescription = st.Tagline
	} else {
		ogDescription = "Listening to " + st.Name
	}
	ogImage := StationLogoURL(base, st)
	if pyStr(now["album_id"]) != "" {
		ogImage = base + "/art/" + pyStr(now["album_id"])
		if pyStr(now["cover_tag"]) != "" {
			ogImage += "?v=" + pyStr(now["cover_tag"])
		}
	}
	ctx["og_description"] = ogDescription
	ctx["og_url"] = base + "/s/" + st.ID
	ctx["og_image"] = ogImage
	renderPage(w, r, http.StatusOK, "station.html", ctx)
}

func handleStationBody(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	renderFragment(w, r, "_station_body.html", stationContext(st))
}

func handleStationLive(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	renderFragment(w, r, "_live.html", map[string]any{"now": NowPlaying(st)})
}

func handleStationHistory(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	now := NowPlaying(st)
	history := HistoryOf(st, 15, now)
	renderFragment(w, r, "_history.html", map[string]any{
		"station": stationToMap(st),
		"history": history,
	})
}

func handleStationStreamInfo(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	base := PublicBase(r)
	indexable := 0
	doNotIndex := 1
	if config.Indexable {
		indexable = 1
		doNotIndex = 0
	}
	body := map[string]any{
		"icy-version":         2,
		"icy-name":            st.Name,
		"icy-main-stream-url": base + "/listen/" + st.ID,
		"icy-logo":            StationLogoURL(base, st),
		"icy-index-metadata":  indexable,
		"icy-do-not-index":    doNotIndex,
	}
	if st.Tagline != "" {
		body["icy-description"] = st.Tagline
	}
	if len(st.Tags) > 0 {
		body["icy-genre"] = strings.Join(st.Tags, ", ")
	}
	if st.Language != "" {
		body["icy-language-codes"] = st.Language
	}
	if st.Country != "" {
		body["icy-country-code"] = st.Country
	}
	w.Header().Set("Cache-Control", "public, max-age=60")
	if config.PublicURL == "" {
		w.Header().Add("Vary", "Host")
	}
	writeJSON(w, http.StatusOK, body)
}

func handleHear(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	presence.Heard(st.ID)
	w.WriteHeader(http.StatusNoContent)
}

func handleStop(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	presence.Stopped(st.ID)
	w.WriteHeader(http.StatusNoContent)
}

func handleListen(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	relay(w, r, st, st.StreamSet[0])
}

func handleListenCodec(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	codec := strings.ToLower(strings.TrimSpace(r.PathValue("codec")))
	if !st.HasCodec(codec) {
		fastAPIError(w, http.StatusNotFound, st.Name+" does not publish "+codec)
		return
	}
	relay(w, r, st, codec)
}

func handleListenOptions(w http.ResponseWriter, r *http.Request) {
	if _, ok := StationOr404(w, r.PathValue("station_id")); !ok {
		return
	}
	for k, v := range corsHeaders {
		w.Header().Set(k, v)
	}
	w.WriteHeader(http.StatusNoContent)
}

func waitForMount(r *http.Request, mount string) {
	for i := 0; i < 40; i++ {
		states := icecast.ListenStates()
		if !icecast.SnapshotIsCurrent() {
			states = icecast.Refresh()
		}
		if _, ok := states[mount]; ok {
			return
		}
		if i == 39 {
			return
		}
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func relay(w http.ResponseWriter, r *http.Request, st *config.Station, codec string) {
	mount := st.MountFor(codec)
	if err := stationruntime.RequestCodec(st.ID, codec); err != nil {
		log.Printf("web: request codec %s for %s: %v", codec, st.ID, err)
	}
	defer func() {
		if err := stationruntime.ReleaseCodec(st.ID, codec); err != nil {
			log.Printf("web: release codec %s for %s: %v", codec, st.ID, err)
		}
	}()
	if _, err := stationruntime.EnsureListening(st.ID); err != nil {
		log.Printf("web: listen %s: %v", st.ID, err)
	}
	waitForMount(r, mount)
	if r.Context().Err() != nil {
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, config.IcecastURL+mount, nil)
	if err != nil {
		fastAPIError(w, http.StatusServiceUnavailable, "stream not on air")
		return
	}
	if wantsICY(r) {
		req.Header.Set("Icy-MetaData", "1")
	}
	resp, err := relayHTTPClient.Do(req)
	if err != nil {
		fastAPIError(w, http.StatusServiceUnavailable, "stream not on air")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		fastAPIError(w, http.StatusServiceUnavailable, "stream not on air")
		return
	}

	token := presence.RelayOpen(st.ID, r.Header.Get("User-Agent"))
	defer presence.RelayClose(st.ID, token)

	icy := st.Name
	if len(st.StreamSet) == 0 || codec != st.StreamSet[0] {
		icy = st.Name + " (" + config.CodecLabel[codec] + ")"
	}
	for k, v := range corsHeaders {
		w.Header().Set(k, v)
	}
	w.Header().Set("Icy-Name", headerText(icy))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Accept-Ranges", "none")
	w.Header().Set("Content-Type", config.CodecMedia[codec])
	for _, name := range icyHeaders {
		if value := resp.Header.Get(name); value != "" {
			w.Header().Set(name, headerText(value))
		}
	}
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			presence.RelayTick(st.ID, token)
		}
		if rerr != nil {
			return
		}
	}
}

func handleStationStart(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	stream := strings.ToLower(strings.TrimSpace(queryFirst(r, "stream")))
	if stream != "" && !st.HasCodec(stream) {
		fastAPIError(w, http.StatusNotFound, st.Name+" does not publish "+stream)
		return
	}
	codec := stream
	if codec == "" {
		codec = st.StreamSet[0]
	}
	started, err := stationruntime.StartStationCodec(st.ID, codec)
	if err != nil {
		log.Printf("web: start station %s: %v", st.ID, err)
		started = false
	}
	writeJSON(w, http.StatusOK, map[string]any{"started": started, "codec": codec})
}

func handleStationState(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	chosen := strings.ToLower(strings.TrimSpace(queryFirst(r, "stream")))
	if chosen == "" {
		chosen = st.StreamSet[0]
	} else if !st.HasCodec(chosen) {
		fastAPIError(w, http.StatusNotFound, st.Name+" does not publish "+chosen)
		return
	}
	states := icecast.ListenStates()
	if _, ok := states[st.MountFor(chosen)]; !ok {
		states = icecast.Refresh()
	}
	_, _, live := icecast.LiveMount(states, st)
	_, streamLive := states[st.MountFor(chosen)]
	out := map[string]any{
		"live":        live,
		"listeners":   icecast.TotalListeners(states, st),
		"stream":      chosen,
		"stream_live": streamLive,
		"streams":     StreamStates(st, states),
	}
	if rt := runtimeState(st); rt != nil {
		out["runtime"] = rt
	}
	writeJSON(w, http.StatusOK, out)
}

func runtimeState(st *config.Station) map[string]any {
	mgr := stationruntime.DefaultManager()
	if mgr == nil || mgr.Runtime(st.ID) == nil {
		return nil
	}
	d, err := mgr.Diagnostics(st.ID)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	out := map[string]any{
		"pick":            d.Product.Pick,
		"listening":       d.Product.Listening,
		"authority":       string(d.Plan.Authority),
		"effective":       string(d.Plan.Effective),
		"degraded_reason": d.Plan.DegradedReason,
		"picker_error":    d.PickerHealth.LastError,
		"picker_ok":       d.PickerHealth.OK,
		"transport_phase": string(d.Transport.Phase),
		"dirty_reason":    d.Transport.DirtyReason,
		"transport_error": d.Transport.LastError,
		"queue_len":       len(d.Queued),
		"generation":      d.Transport.Generation,
		"boot_id":         d.Transport.BootID,
		"active_slot":     string(d.Transport.ActiveSlot),
		"active_token":    d.Transport.ActiveToken,
		"grace_till":      d.Demand.GraceTill,
		"hold":            d.Demand.Hold,
		"sources":         d.Demand.Sources,
	}
	if d.Current != nil {
		out["current_slot"] = string(d.Current.ID)
		out["current_track"] = d.Current.TrackID
		out["current_origin"] = string(d.Current.Origin)
	}
	if len(d.Transport.Mounts) > 0 {
		out["mounts"] = d.Transport.Mounts
	}
	if d.Directive != nil && d.Directive.Active() {
		out["directive"] = map[string]any{
			"kind":      d.Directive.Kind,
			"direction": d.Directive.Direction,
			"remaining": d.Directive.Remaining,
		}
	}
	return out
}
