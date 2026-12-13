# czn-launch

Start Chaos Zero Nightmare from your Steam/Proton entry without the STOVE launcher.
It's a Go port of the CZN parts of Nadare (https://github.com/frostlinuxdev/nadare).

- `czn` (Linux) signs in to STOVE, updates the game files, makes a fresh game token
  before every start, and then runs the stub through Steam's Proton in place of STOVE.
- `czn-stub.exe` (runs inside Proton) answers the game's launcher pipe with that
  token and starts `ssr-stove-shield.exe`.

## Build

You need `go` and `make` (pacman -S go make). For the keyring, install `libsecret`,
which provides `secret-tool`.

```bash
make tidy        # first time only: fetches the TLS library (utls)
make             # builds czn and czn-stub.exe (no console window)
make install     # copies both to ~/.local/bin
```

Other targets:

- `make stub-console` builds the stub with a console window that shows its log.
- `make stdtls` builds `czn` with plain Go TLS.
- `make uninstall` removes `czn` and `czn-stub.exe` from `~/.local/bin`.
- `make clean` deletes the built files from the project folder.

To install somewhere else, use `make install PREFIX=/usr/local` and change the path
in your Steam launch option to match.

## Use

1. Sign in once from a terminal:

   ```bash
   ./czn login
   ```

   A QR code opens. Scan it with the STOVE mobile app.

2. In Steam, open your CZN entry → Properties → Launch Options and enter:

   ```
   /home/YOU/.local/bin/czn run %command%
   ```

   Environment variables go in front of `czn`, and the game will see them. For
   example, the old launch option `PROTON_USE_WINED3D=1 %command%` becomes:

   ```
   PROTON_USE_WINED3D=1 /home/YOU/.local/bin/czn run %command%
   ```

3. Press Play. `czn` updates the game files if a new version is out. Steam then
   starts Proton, which runs the stub with your game token in place of STOVE.

`czn logout` deletes the saved login.

## Updates

`czn run` checks STOVE's download server every time you press Play and downloads
only the client files that changed (about 270 MB in total). Each file is checked by
md5 before it replaces the old one. If the check fails (offline, server change), the
installed version starts anyway. Add `CZN_SKIP_UPDATE=1` in front of `czn` in the
launch options to skip the check.

To update without starting the game:

```bash
CZN_PREFIX=~/.local/share/Steam/steamapps/compatdata/APPID/pfx ./czn update          # changed files only
CZN_PREFIX=~/.local/share/Steam/steamapps/compatdata/APPID/pfx ./czn update --full   # re-check every file
```

The game downloads its own content (several GB) itself after it starts.
The installed version comes from STOVE's `GameManifest_STOVE_CHAOSZERO.upf`, so the
game must have been installed by STOVE once. Files a new version no longer ships
are left in place; they do no harm.

## Notes

- The game is found by searching the Proton prefix for `bin/ssr-stove-shield.exe`.
  If the search doesn't find it, set `CZN_GAME_DIR=/path/to/the/folder/with/bin` in
  front of the command in the launch options.
- WebView2 and the VC++ runtime must be in the prefix. Your STOVE install already put
  them there.
- If the game's terms change, `czn` will say so. Accept them once in the official
  STOVE launcher.
- If the STOVE login keeps failing with a network or reset error, that's the TLS
  fingerprint. If you suspect the default build, try `go build -tags stdtls -o czn .`
  for plain Go TLS.
- Keep STOVE installed. You need it for new terms, for repairs, and as a fallback
  when an update breaks `czn`. Clear the launch option and STOVE starts as before.
- Using a program other than STOVE to sign in can break Smilegate's terms. The game
  itself isn't modified.

## Exit codes

- 3 from `czn`: run `czn login` again.
- 3 from the stub: the game never connected (a game update may have changed the pipe).
- 4 from the stub: the game refused the session.

## License

GPL-3.0-only. The login code is derived from Nadare's `auth.py`, which comes from
yporoc/ChaosZeroNightmareLauncher-Lite. The updater is derived from Nadare's
`update.py`.
