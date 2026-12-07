# FTPort

Client FTP · FTPS · SFTP per macOS (Go + Wails), con CLI JSON pensata per Claude.

- App: schede per più siti, navigazione, coda trasferimenti con avviso di sovrascrittura, caricamento sicuro, sincronizzazione cartelle, modifica remota con upload al salvataggio, siti in sottocartelle, import da FileZilla e Transmit.
- CLI `ftport`: `ftport help`. Password nel Portachiavi di macOS, mai stampate.

## Build

```bash
wails build -clean && go build -o build/bin/ftport ./cmd/ftport
```
