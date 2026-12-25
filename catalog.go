package main

// Everything here is optional polish. A public repo that is not listed still shows up by itself
// as soon as it publishes an .exe, .apk or .ipa, or has a GitHub Pages site.

const (
	owner    = "NB6RULES"
	selfRepo = "NB6-Launcher"
	selfFile = "NB6-Launcher.exe"
)

// setup describes an app whose download is an installer. Paths are below %LOCALAPPDATA%.
type setup struct {
	Exe     string   // the installed program
	Version []string // text files that may hold the installed version, newest layout first
}

type entry struct {
	Name, Desc string
	Titles     map[string]string // platform -> name, when a platform's app is called something else
	Notes      map[string]string // platform -> what will not work in the sandbox
	Web        string
	Source     string // SideStore and AltStore source, when it is not a source.json in the release
	Setup      *setup
	Hide       bool
}

var catalog = map[string]entry{
	"QuietFeed": {Name: "Quiet Feed", Desc: "Social apps without the noise"},
	"OBRA-Essentials": {Name: "OBRA Essentials", Desc: "Cones, GPS runs, 3D, FarLink and tools",
		Source: "https://raw.githubusercontent.com/NB6RULES/OBRA-Essentials/main/source.json",
		Titles: map[string]string{"windows": "OBRA Run Analyzer"},
		Notes: map[string]string{
			"android": "Bluetooth and AR cones need a real phone.",
			"ios":     "Bluetooth, LiDAR and AR cones need a real iPhone.",
		}},
	"OBRA-powersupply":    {Name: "PSU Studio", Desc: "MP711128 bench power supply control"},
	"Front-Wing-Designer": {Name: "Front Wing Designer", Desc: "Front wing geometry, CFD and STEP export"},
	"PhonePad": {Name: "PhonePad", Desc: "Mirror and control your real phone",
		Setup: &setup{Exe: "Programs/PhonePad/PhonePad.exe",
			Version: []string{"Programs/PhonePad/_internal/VERSION", "PhonePad/app/VERSION"}}},
	"TeleStream": {Name: "TeleStream", Desc: "Stream video from Telegram chats", Web: "https://nb6rules.github.io/TeleStream/",
		Source: "https://raw.githubusercontent.com/NB6RULES/TeleStream/main/sources.json"},
	"Bahrain-Speed-Camera": {Name: "Bahrain Speed Camera", Desc: "Speed camera alerts by GPS",
		Notes: map[string]string{"android": "Set a position in the emulator's own menu, under Location."}},
	"Tool-Track":    {Name: "ToolTrack", Desc: "RFID toolbox monitoring"},
	"FabCompressor": {Name: "Fab Compressor", Desc: "Batch image and video compression"},
	"airfoil-cfd-studio": {Name: "Airfoil CFD Studio", Desc: "2D aerofoil flow and pressure",
		Web: "https://airfoil-cfd-studio.streamlit.app/?embed=true"},
	"Linkage-Designer": {Name: "Linkage Designer", Desc: "Pinned mechanism sketching"},
	"Cusat-Mech-Drive": {Name: "CUSAT Mech Drive", Desc: "Mechanical notes library"},
	"Urumi-Vision-Web": {Name: "Urumi Vision"},

	"Pixel-Art": {Name: "Pixel Art", Desc: "Bead placement pattern maker"},

	"NB6RULES":             {Hide: true}, // portfolio site
	"fab-purely-html-site": {Hide: true}, // Fab Academy site
	selfRepo:               {Hide: true}, // this program updates itself separately
}
