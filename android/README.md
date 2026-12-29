# StreamBox for Android — the relay in your pocket

The app shows your home StreamBox to the TVs at another place, such as a
friend's flat, through the VPN that only this phone or tablet has. The TVs
there list "StreamBox (via Tablet)" in their media apps, browse it and play
from it; they never need the VPN. It is a native Kotlin implementation of the
protocol `streambox relay` speaks (`internal/relay/`), not a wrapper around the
Go binary.

- **Share**: checks (home server, VPN, Wi-Fi, address clash), one switch to
  share with the TVs on this Wi-Fi, what the TVs are doing, and auto-share:
  sharing starts by itself when the device joins a Wi-Fi you chose.
- **Library**: the server's web UI in a WebView, through the relay while
  sharing, so its Play on TV menu finds the TVs here.
- **Take with you**: tick videos to keep on the device. They download at once
  and play on the TV here even while the VPN is down (Play on TV from this
  list uses the description the cache kept). While sharing, each video says
  whether it is Ready (here whole), Plays now (the VPN carries 1.3 times its
  bitrate), or Starts in N min, at full quality: the wait Play on TV would
  hold it for, so that the rest downloads before the TV gets there.
- A Quick Settings tile starts and stops sharing.

> **Devices.** `minSdk` is 29 (Android 10), so an old tablet at the other
> place can be the relay; compile and target SDK are 37 (Android 17). The JVM
> tests and an interop test against a real server cover the relay core; the
> Android layer has not yet run on a device or emulator (this machine has no
> KVM). Test on a device before relying on it.

> **Target host:** Fedora Linux, like the rest of the repository.

## Layout

```
app/src/main/java/io/github/jsnjack/streambox/
  core/       The relay, in plain Kotlin and java.* (no Android imports), so
              JVM tests cover it: HTTP/1.1 client and server (SUBSCRIBE and
              NOTIFY, Host kept, no transparent gzip), XML, SSDP announce and
              search, GENA, the read-ahead cache, the TV controller with the
              Samsung retry ladder, /ui/tv, and Relay, which ties them up.
  platform/   Android: the foreground service, settings, networks, auto-share
              receiver, Quick Settings tile, notifications.
  ui/         Compose screens and the view model.
```

The core mirrors the Go relay's decisions, documented in the repository's
AGENTS.md ("Relay (StreamBox Away)"): 1 MiB blocks, 4 download workers,
priorities (the block a TV waits for, index blocks, 16 MiB ahead, the rest,
kept videos, the next episode), TVs held until data arrives, Prepare waiting
up to 15 s for the first and last block, played ranges reported every 10 s
and once more on stop.

Android specifics:

- **Sockets to the TVs go out on the Wi-Fi.** A VPN that takes all traffic
  would otherwise route them into the tunnel. `RelayConfig.bindToNetwork`
  and `bindDatagram` bind them with `Network.bindSocket`, and the video URLs
  handed to TVs use the Wi-Fi address.
- **Foreground service** `RelayService`: type `connectedDevice` while sharing,
  `dataSync` while only downloading (Android 15 limits that to six hours a
  day). It holds the multicast lock while sharing, and a partial wake lock
  only while TVs or downloads are active (renewed every update, lapsing after
  10 idle minutes). It stops when the shared Wi-Fi goes away for 15 s.
- **Auto-share** registers a Wi-Fi callback with a PendingIntent, so it fires
  without the app running; it is renewed after a reboot or an update. Android
  12+ may refuse a foreground service started from the background; then a
  notification asks for a tap. Allowing StreamBox to run in the background
  (battery optimisation off) avoids that.
- **Cache** lives in `noBackupFilesDir/relay`, up to the size set in the app
  (16 GB by default), at most 2 GB less than the free space.

## Permissions

| Permission | Why |
|---|---|
| `INTERNET`, `ACCESS_NETWORK_STATE`, `ACCESS_WIFI_STATE` | Reach the server over the VPN and the TVs; find the Wi-Fi and VPN. |
| `CHANGE_WIFI_MULTICAST_STATE` | Receive the TVs' SSDP searches (multicast lock); qualifies the `connectedDevice` service type. |
| `ACCESS_LOCAL_NETWORK` | Android 17 asks the user before an app talks to local devices; requested before sharing. |
| `FOREGROUND_SERVICE`, `…_CONNECTED_DEVICE`, `…_DATA_SYNC`, `WAKE_LOCK` | Keep sharing and downloading with the screen off. |
| `POST_NOTIFICATIONS` | The sharing notification and its Stop button; asked on the first share. |
| `RECEIVE_BOOT_COMPLETED`, `REQUEST_IGNORE_BATTERY_OPTIMIZATIONS` | Auto-share after a reboot, and starting in the background. |

No location permission: networks are recognised by their address range and
gateway, not their name.

**Cleartext HTTP is intentional.** `res/xml/network_security_config.xml`
allows it to any host: the home server, the TVs and the relay on 127.0.0.1
speak plain HTTP on private networks (DLNA has no TLS), and the server's
address is the user's own. The VPN encrypts the way home.

**No backups.** The settings hold the pairing token, which lets its holder
browse the home server; `allowBackup` is off and the extraction rules exclude
everything.

## Pinned versions

`build.gradle.kts`, `app/build.gradle.kts`, `gradle/wrapper/gradle-wrapper.properties`
and `gradle/gradle-daemon-jvm.properties` pin these, the same as the other
apps (AGENTS.android.md).

| Component | Version |
|---|---|
| Build JDK | 25 (Gradle downloads it when no JDK 25 is installed) |
| Android SDK platform | `android-37.0` (Gradle installs it when missing) |
| Android build-tools | `37.0.0` |
| Gradle | 9.8.1 (`./gradlew` downloads it on first build) |
| Android Gradle Plugin | 9.4.1 |
| Kotlin | 2.4.21 |
| Compose BOM | 2026.09.00 |

The `*.lockfile`s under `android/` pin every library and Gradle plugin,
transitive ones included, and the build fails when a resolved version differs
from them. After changing a dependency or the toolchain, run `make lock` from
the repository root and commit the lockfiles with the change.

## Bootstrap a fresh Fedora machine

```bash
# 1. Any Java 17+ runtime starts ./gradlew; Gradle provisions the build JDK
sudo dnf install -y java-25-openjdk-headless

# 2. Android CLI
mkdir -p ~/.local/bin
curl -fL -o ~/.local/bin/android https://dl.google.com/android/cli/latest/linux_x86_64/android-cli
chmod +x ~/.local/bin/android

# 3. SDK with platform-tools; the first run records the SDK licence
android --no-metrics --sdk="$HOME/Android/Sdk" sdk install platform-tools

# 4. Tell Gradle where the SDK lives (local.properties is gitignored)
echo "sdk.dir=$HOME/Android/Sdk" > android/local.properties

# 5. First build, from the repository root
make apk
```

## Design

The screens follow DeskLink's design (`docs/design.md` in jsnjack/desklink):
a big Montserrat title with the state under it, flat 18 dp cards of rows on
GNOME's warm greys, one blue main action, and a dot beside words for every
status. `ui/Theme.kt` holds the colours and type, `ui/PageParts.kt` the parts.
Each screen is a `…Page` composable that takes only its state and actions, so
`make screenshots` can render it; the `…Screen` beside it connects the view
model. A tablet in landscape has its tabs at the side. Library shows the
server's own web page.

## Build, test, install

From the repository root:

| Command | What it does |
|---|---|
| `make apk` | Debug APK at `bin/streambox.apk`, versioned from `monova`. |
| `make android-check` | The APK, the JVM tests and Android lint. |
| `make screenshots` | Renders the screens on the JVM, tablet and phone, light and dark, into `bin/screenshots`. |
| `make lock` | Writes the Gradle lockfiles again after a dependency or toolchain change. |
| `make install` | `adb install -r bin/streambox.apk` on the connected device. |
| `make logs` | `adb logcat -s StreamBox`: relay events, TV commands, errors. The pairing token is never logged. |
| `make release-apk` | Minified, non-debuggable APK at `bin/release/streambox.apk`, signed with the personal app key and checked against `APP_CERT_SHA256`. |

`make release` runs `make check` and `make android-check`, uploads the CLI
archives and `streambox.apk` to the GitHub release `v<monova version>` (the
Away page links there), then `make publish-apk` puts the APK on the install
page https://jsnjack.github.io/android-apps/.

The version code is `major * 1,000,000 + minor * 1,000 + patch` of the
`monova` version, so every release installs over the last one.

### Finding a real server

`SsdpTest` searches this machine's network for the server that
`STREAMBOX_E2E_FIND=10.0.0.5:8080` names, and prints what multicast alone
found.

### The relay against a real server

`InteropTest` pairs with a running `streambox` that has `relay_secret` set,
starts the Kotlin relay on loopback and checks device.xml, Browse links,
a whole video through the cache, the admin refusal, the hello and the final
watch report. It is skipped unless told where the server is:

```bash
cd android
STREAMBOX_E2E_SERVER=http://10.0.0.5:8080 \
STREAMBOX_E2E_CODE=ABCD-EFGH \
STREAMBOX_E2E_FILE=/path/to/the/only/video.mkv \
  ./gradlew :app:testDebugUnitTest --tests '*InteropTest'
```

The code comes from the server's Away page (`/ui/away`); a blank code
(`STREAMBOX_E2E_CODE=" "`) pairs as at home, which works when the server
counts this machine as an admin. The media folder must hold exactly that
one video.

## Pairing

At home, the pairing screen sends an SSDP search on the Wi-Fi and lists the
StreamBox servers that answer (relays, named "… (via …)", are left out). It
asks the multicast group and every address of the Wi-Fi's /24, because
multicast does not always reach the server: a firewall that drops IGMP can make
the router forget that the server listens.
**Pair** under one of them pairs without a code: the server trusts a
device on its admin networks that sends `X-StreamBox-Pair` and names it by
IP address. Over a VPN that ends on the server, its address alone does the
same.

From any other network, open **Watch elsewhere** (`/ui/away`) on the
server. Scan its QR code with the phone's camera and open the link: the
pairing page's **Open in the StreamBox app** button hands the app
`streambox://pair?server=…&code=…`. Or type the server's address and the
code in the app.
