package genres

// Builtin holds the small, deliberately conservative set of spelling and
// abbreviation equivalences applied to stored labels. Keys are folded labels.
// It never carries genre judgement: "math rock" is not folded into Post Rock and
// "progressive metal" is left alone because a human has to decide those.
var Builtin = map[string]string{
	// progressive
	"prog":              "Progressive Rock",
	"prog rock":         "Progressive Rock",
	"progressive":       "Progressive Rock",
	"rock progresivo":   "Progressive Rock",
	"rock progressivo":  "Progressive Rock",
	"progressieve rock": "Progressive Rock",
	"neo prog":          "Progressive Rock",
	"neoprog":           "Progressive Rock",
	// alternative
	"alt":                   "Alternative Rock",
	"alt rock":              "Alternative Rock",
	"alternative":           "Alternative Rock",
	"rock alternative rock": "Alternative Rock",
	// psychedelic
	"psych":       "Psychedelic Rock",
	"psychedelic": "Psychedelic Rock",
	// separators / spelling only
	"post rock":        "Post Rock",
	"postrock":         "Post Rock",
	"art rock":         "Art Rock",
	"artrock":          "Art Rock",
	"synth pop":        "Synth Pop",
	"synthpop":         "Synth Pop",
	"hip hop":          "Hip Hop",
	"hiphop":           "Hip Hop",
	"drum n bass":      "Drum and Bass",
	"drum and bass":    "Drum and Bass",
	"dnb":              "Drum and Bass",
	"r and b":          "R&B",
	"rnb":              "R&B",
	"rhythm and blues": "R&B",
}

// NonGenre lists provider tags that are not genres at all — countries, decades,
// listening habits, moods and release formats. It is only consulted for labels
// imported from a provider; a tag the library itself carries is left alone.
var NonGenre = map[string]struct{}{
	"seen live": {}, "favorites": {}, "favourites": {}, "favorite": {}, "favourite": {},
	"love": {}, "awesome": {}, "good": {}, "best": {}, "all": {}, "misc": {}, "unknown": {},
	"albums i own": {}, "want to see live": {}, "british": {}, "american": {}, "usa": {},
	"uk": {}, "england": {}, "britain": {}, "english": {}, "scottish": {}, "welsh": {},
	"irish": {}, "swedish": {}, "norwegian": {}, "finnish": {}, "danish": {}, "dutch": {},
	"german": {}, "french": {}, "italian": {}, "spanish": {}, "portuguese": {}, "greek": {},
	"polish": {}, "russian": {}, "belgian": {}, "swiss": {}, "austrian": {}, "icelandic": {},
	"canadian": {}, "australian": {}, "new zealand": {}, "japanese": {}, "korean": {},
	"chinese": {}, "argentine": {}, "argentinian": {}, "chile": {}, "uruguay": {},
	"uruguayan": {}, "spain": {}, "mexico": {}, "mexican": {}, "brazil": {}, "brazilian": {},
	"argentina": {}, "peruvian": {}, "colombian": {}, "cuban": {},
	// country and region names, in English and in the language people tag in
	"france": {}, "francia": {}, "italy": {}, "italia": {}, "germany": {}, "deutschland": {},
	"sweden": {}, "sverige": {}, "japan": {}, "japon": {}, "norway": {}, "denmark": {},
	"finland": {}, "holland": {}, "netherlands": {}, "belgium": {}, "switzerland": {},
	"austria": {}, "poland": {}, "russia": {}, "greece": {}, "turkey": {}, "israel": {},
	"india": {}, "china": {}, "korea": {}, "canada": {}, "australia": {}, "ireland": {},
	"scotland": {}, "wales": {}, "portugal": {}, "espana": {}, "peru": {}, "colombia": {},
	"venezuela": {}, "ecuador": {}, "bolivia": {}, "paraguay": {}, "cuba": {}, "puerto rico": {},
	"united states": {}, "united kingdom": {}, "great britain": {}, "europe": {},
	"latin america": {}, "south america": {},
	"60s": {}, "70s": {}, "80s": {}, "90s": {}, "00s": {}, "1960s": {}, "1970s": {},
	"1980s": {}, "1990s": {}, "2000s": {},
	"female vocalists": {}, "male vocalists": {}, "instrumental": {}, "instrumental rock": {},
	// performative, editorial and mood words that providers tag as genres
	"instrumental music": {}, "vocals": {}, "vocal": {}, "acapella": {}, "a cappella": {},
	"karaoke": {}, "cover": {}, "covers": {}, "live": {}, "live recording": {}, "studio": {},
	"bootleg": {}, "demo": {}, "remix": {}, "remixes": {}, "single": {}, "ep": {},
	"album": {}, "compilation": {}, "greatest hits": {}, "soundtrack": {}, "score": {},
	"ost": {}, "mixtape": {}, "playlist": {}, "radio edit": {}, "atmospheric": {},
	"melancholic": {}, "melancholy": {}, "energetic": {}, "beautiful": {}, "epic": {},
	"chill": {}, "relaxing": {}, "dreamy": {}, "dark": {}, "happy": {}, "sad": {},
	"aggressive": {}, "calm": {}, "mellow": {}, "uplifting": {}, "emotional": {},
	"moody": {}, "spacey": {}, "under 2000 listeners": {}, "top 100": {}, "spotify": {},
	"youtube": {}, "mp3": {},
}

var acronyms = map[string]struct{}{
	"r&b": {}, "idm": {}, "edm": {}, "uk": {}, "us": {}, "usa": {}, "dj": {}, "mc": {},
	"d&b": {}, "dnb": {}, "synthpop": {}, "ebm": {},
}
