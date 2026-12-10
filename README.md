# FTPort

A native macOS client for **FTP, FTPS and SFTP**, built with Go and [Wails v2](https://wails.io), plus `ftport`, a command-line tool with JSON output designed to be driven by scripts and AI agents such as Claude.

> The app's interface is in Italian. The CLI's help and output are in English.

## Features

**Desktop app**

- Tabs for working on several sites at once, with sites organised in folders.
- A transfer queue with parallel workers, overwrite policies (ask, skip, overwrite, only if different) and cancellation.
- Safe uploads: each file is written to a temporary name and then renamed. When a file is replaced, its permissions are kept.
- Folder sync in both directions, with exclusions and a preview that lists every deletion before anything runs. Deleted local files go to the Trash.
- Remote editing: open a remote file in any editor and it is uploaded every time you save.
- Version history: every upload, download, sync, edit and deletion is recorded in a per-site git repository, so you can browse, diff and restore earlier versions. No `git` binary is needed.
- Import from FileZilla and Transmit.
- Per-site protections: **read-only** and **no-delete**, enforced in both the app and the CLI.

**Security**

- Passwords are stored in the macOS Keychain and never printed or written to disk. Sites can also be set to ask for the password every time.
- SFTP host keys are checked against `known_hosts` or a key you accepted for that site. Unknown keys are never accepted silently, and revoked keys (`@revoked`) are refused.
- Untrusted FTPS certificates need your explicit confirmation.
- SFTP supports password, key file (with passphrase) and SSH agent authentication.

**CLI (`ftport`)**

- Every command prints one JSON object: `{"ok":true,...}` or `{"ok":false,"error":"..."}`.
- It uses the same sites, Keychain entries and history as the app.
- Commands: `ls`, `stat`, `cat`, `write`, `get`, `put`, `sync`, `mkdir`, `mv`, `rm`, `chmod` and `history`, plus site and folder management.
- Destructive operations are guarded: `sync --delete` requires `--yes`, `mv` never overwrites without `--force`, and `rm` refuses the site root.

## Requirements

- macOS 10.13 or later. The app is macOS-only and uses cgo for the Trash and case-sensitivity checks.
- Go 1.26 or later.
- Node.js and npm, for the frontend.
- Wails CLI v2: `go install github.com/wailsapp/wails/v2/cmd/wails@latest`

## Build

```bash
wails build -clean
go build -o build/bin/ftport ./cmd/ftport
```

This produces `build/bin/FTPort.app` and the `build/bin/ftport` CLI. To install them:

```bash
cp -R build/bin/FTPort.app /Applications/
cp build/bin/ftport ~/.local/bin/ftport   # or anywhere on your PATH
```

For development with live reload, run `wails dev`.

## CLI quick start

```bash
ftport help
ftport sites add --name example --host ftp.example.com --protocol sftp --user me --password-stdin
ftport ls example /var/www
ftport get example /var/www/index.php ./index.php
ftport sync example ./site /var/www --up --dry-run
ftport history versions example /var/www/index.php
```

A site can be referred to by its id, `"Folder/Name"` or a unique name. For non-interactive use without the Keychain, set `FTPORT_PASSWORD`.

## Data

| What | Where |
| --- | --- |
| Sites and folders | `~/Library/Application Support/FTPort/sites.json` |
| Settings | `~/Library/Application Support/FTPort/settings.json` |
| Version history | `~/Library/Application Support/FTPort/history/<site-id>.git` |
| Passwords | macOS Keychain, service `FTPort` |

Set `FTPORT_HOME` to use a different data directory, for example in tests.

## Tests

```bash
go vet ./... && go test ./... && (cd frontend && npm run build)
```

Most tests run against an in-memory client and a fake FTP server, so they need no network. The remote-editing tests that do use the network run only when `FTPORT_TEST_SITE` and `FTPORT_TEST_FILE` are set.

## Project layout

| Path | Contents |
| --- | --- |
| `main.go`, `app.go` | Wails app and the methods exposed to the frontend |
| `core/` | Protocol-independent logic shared by the app and the CLI: protocols, queue, sync, remote editing, history, importers |
| `cmd/ftport/` | The CLI |
| `frontend/` | Vite + vanilla JS UI (`frontend/wailsjs/` is generated) |
| `third_party/jlaffaye-ftp/` | Vendored [jlaffaye/ftp](https://github.com/jlaffaye/ftp) v0.2.4 with one patch for ProFTPD symlinks in MLSD listings (see its README) |

## License

[MIT](LICENSE). The vendored `third_party/jlaffaye-ftp` keeps its own ISC license.
