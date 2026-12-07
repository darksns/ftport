# FTPort

Client FTP / FTPS / SFTP per macOS in Go + Wails v2, più una CLI `ftport` con output JSON pensata per Claude. Interfaccia e messaggi all'utente in **italiano**.

## Struttura

- `main.go`, `app.go`: app Wails. `App` espone al frontend i metodi pubblici (bindings), gli eventi vanno via `runtime.EventsEmit` (`job`, `edit`).
- `core/`: tutta la logica condivisa tra app e CLI.
  - `client.go`: interfaccia `Client` indipendente dal protocollo, `Connect(site, password)`; `ftp.go` (FTP/FTPS, TLS limitato a 1.2 per evitare l'errore 451 negli upload), `sftp.go`, `certs.go` (certificati FTPS non fidati → errore `CERT_UNTRUSTED:{json}`).
  - `store.go`: siti e cartelle (`sites.json`), password nel Portachiavi (servizio `FTPort`, migrazione da `Ponte`).
  - `settings.go`: impostazioni dell'app (`settings.json`).
  - `queue.go`, `transfer.go`: coda trasferimenti, policy di sovrascrittura, upload atomici.
  - `sync.go`: sincronizzazione cartelle (piano + esecuzione, esclusioni).
  - `edit.go`: modifica remota, cioè scarica, apre nell'editor, controlla il file con fsnotify e lo ricarica a ogni salvataggio.
  - `importers.go`: import da FileZilla e Transmit.
- `cmd/ftport/main.go`: CLI (`ftport help`), ogni comando stampa `{"ok":true,...}` / `{"ok":false,"error":"..."}`.
- `frontend/`: Vite + JS vanilla, senza framework. `src/main.js` (tutta la UI, stato in `S`), `src/style.css`, `src/icons.js` (icone SVG lineari: usa quelle, niente emoji).
- `frontend/wailsjs/`: bindings **generati**, non modificarli a mano.

## Build, test, installazione

```bash
wails build -clean && go build -o build/bin/ftport ./cmd/ftport
```

- `wails` è in `~/go/bin` (non nel PATH di default): `export PATH=$HOME/go/bin:$PATH`.
- Dopo aver aggiunto o cambiato metodi di `App` o campi delle struct esposte: `wails generate module`. Il comando rende eseguibili i file in `frontend/wailsjs/runtime/`; riportali a 644 (`chmod 644 frontend/wailsjs/runtime/*`) per non sporcare il diff.
- Verifica rapida: `go vet . ./core && go test ./core && (cd frontend && npm run build)`.
- I test di rete di `edit_test.go` girano solo con `FTPORT_TEST_SITE=<sito> FTPORT_TEST_FILE=<percorso remoto>`.
- **Installazione**: l'utente usa la copia in `/Applications/FTPort.app` e la CLI in `~/.local/bin/ftport`. Dopo la build vanno sostituite entrambe, altrimenti non vede le modifiche:
  ```bash
  rm -rf /Applications/FTPort.app && cp -R build/bin/FTPort.app /Applications/ && cp build/bin/ftport ~/.local/bin/ftport
  ```

## Dati e variabili d'ambiente

- Dati: `~/Library/Application Support/FTPort/` (`sites.json`, `settings.json`); `FTPORT_HOME` la sostituisce (utile nei test).
- `FTPORT_PASSWORD`: password per la CLI senza Portachiavi.
- Le password non vanno mai stampate né scritte su file.

## Comportamenti da conoscere

- **Modifica remota**: se il sito ha `localPath`, la copia va in `localPath/<percorso relativo a remotePath>` e resta dopo la chiusura (fa da backup); se il file è fuori da `remotePath` o non c'è `localPath`, va in `~/Library/Caches/FTPort/edit/<id-sito>/…` e viene cancellata alla chiusura. Se la copia locale esiste già ed è diversa da quella del server (e non è stata caricata da questa sessione), `Editor.Open` non la sovrascrive: restituisce `LOCAL_DIFFERS:{json}` e l'app chiede se aprire la copia locale (`mode` "local", caricata al primo salvataggio) o quella del server ("server"). Gli upload di uno stesso file sono in serie: un salvataggio durante un upload viene caricato subito dopo.
- **Primo collegamento**: se il sito non ha `localPath` e `backupAsked` è falso, compare un popup che propone `~/FTPort-backup/<cartella>/<sito>`. È facoltativo e viene mostrato una volta sola.
- `localPath` è anche la cartella proposta nella sincronizzazione.
- Siti `readOnly` / `noDelete`: rispettarli sia nell'app sia nella CLI.
- Confronto date ("solo se diversi", sync): se il server FTP non elenca i secondi (MLSD) o non permette di impostare la data (MFMT), `ExactTimes` è falso e si ricarica solo un file locale più recente di quello remoto, altrimenti ogni sync ricaricherebbe tutto.
- Nuovo file, rinomina (app) e `ftport mv` (senza `--force`) non sovrascrivono mai un elemento esistente.
- `core/mem_test.go` ha un `Client` in memoria (`memFS`) per testare trasferimenti, sync e modifica remota senza server.
- Un sito si identifica con id, `"Cartella/Nome"` o nome univoco (`Store.Find`).

## Convenzioni

- Commit in italiano, direttamente su `main` (nessuna PR), push su `origin` (`github.com/darksns/ftport`).
- Codice Go formattato con `gofmt`; commenti in inglese, testi UI in italiano.
- Se cambiano i comandi della CLI, aggiorna anche la skill `~/.claude/skills/ftport/SKILL.md`.
