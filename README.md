# NB6 Launcher

All my apps in one Windows window: what is out of date, one click to open, and phone apps running on the PC.

<img src="docs/launcher.png" width="760" alt="The launcher, with a row for each app and a column each for Windows, Android, iPhone and Web">

**[Download NB6-Launcher.exe](https://github.com/NB6RULES/NB6-Launcher/releases/latest/download/NB6-Launcher.exe)** for Windows 10 or 11, 64-bit. There is no installer. It isn't code-signed, so Windows may warn you the first time.

## What it does

- Finds every public repo of mine that publishes an `.exe`, `.apk` or `.ipa`, or has a web app. New ones appear by themselves.
- Compares what you have with the newest release. It also recognises apps already on your Desktop or in Downloads, and apps that updated themselves.
- Opens anything with one click, and fetches it first if needed. Downloads must match the checksum GitHub publishes.
- **⋯** on an app has its download links, its SideStore source, and older versions to roll back to.

## Where apps run

| Kind | Where |
| --- | --- |
| Windows | Their own window, like any other program. They are not sandboxed. |
| Web | Inside the launcher |
| Android | A private Android 15 phone. Setup downloads 2.2 GB from Google and needs 16 GB free. |
| iPhone | A virtual iPhone from [vphone-windows](https://github.com/atomsprout/vphone-windows), a separate program. Needs 16 GB of memory, about 75 GB free, and works best with an NVIDIA card. |

Bluetooth, LiDAR and AR need a real phone.

## Good to know

- GitHub allows 60 checks an hour without an account. A normal check uses about 10.
- When a new launcher is out, a bar at the top says so. It installs only when you press **Update launcher**.
- Everything is in `%LOCALAPPDATA%\NB6Launcher`. To remove the launcher, untick the sign-in option, then delete that folder and the exe.
- The Android emulator needs Windows Hypervisor Platform. The launcher offers to turn it on if it's off.

## Build

`go build -ldflags "-H windowsgui" -o NB6-Launcher.exe .` The libraries are in `vendor`, so nothing else is needed.

To release, change `VERSION` and push to `main`. To give an app a nicer name or description, edit `catalog.go` and put an icon in `ui/icons`.
