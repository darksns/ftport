# FTPort

Client FTP / FTPS / SFTP per macOS in Go + Wails v2, più una CLI `ftport` con output JSON pensata per Claude. Interfaccia e messaggi all'utente in **italiano**.

## Struttura

- `main.go`, `app.go`: app Wails. `App` espone al frontend i metodi pubblici (bindings), gli eventi vanno via `runtime.EventsEmit` (`job`, `edit`).
- `core/`: tutta la logica condivisa tra app e CLI.
  - `client.go`: interfaccia `Client` indipendente dal protocollo, `Connect(site, password)`; `ftp.go` (FTP/FTPS, TLS limitato a 1.2 per evitare l'errore 451 negli upload; senza MLSD elenca con `LIST -a` per vedere i file nascosti, e torna a `LIST` se il server non lo capisce; `SITE CHMOD` e lettura dei permessi con MLST/STAT passano dal campo non esportato `conn` di jlaffaye/ftp, controllato da `TestFTPControlConn`), `sftp.go` (chiavi host accettate per sito in `trustedHostKey` o presenti in known_hosts, altrimenti errore `HOSTKEY_UNTRUSTED:{json}` e l'app chiede; niente più accettazione automatica al primo collegamento), `certs.go` (certificati FTPS non fidati → errore `CERT_UNTRUSTED:{json}`).
  - `store.go`: siti e cartelle (`sites.json`), password nel Portachiavi (servizio `FTPort`, migrazione da `Ponte`).
  - `settings.go`: impostazioni dell'app (`settings.json`).
  - `queue.go`, `transfer.go`: coda trasferimenti, policy di sovrascrittura, upload atomici.
  - `sync.go`: sincronizzazione cartelle (piano + esecuzione, esclusioni).
  - `edit.go`: modifica remota, cioè scarica, apre nell'editor, controlla il file con fsnotify e lo ricarica a ogni salvataggio.
  - `importers.go`: import da FileZilla e Transmit.
  - `history.go`: storico delle versioni, un repository git bare per sito (go-git, niente binario `git`).
- `cmd/ftport/main.go`: CLI (`ftport help`), ogni comando stampa `{"ok":true,...}` / `{"ok":false,"error":"..."}`.
- `frontend/`: Vite + JS vanilla, senza framework. `src/main.js` (tutta la UI, stato in `S`), `src/style.css`, `src/icons.js` (icone SVG lineari: usa quelle, niente emoji).
- `frontend/wailsjs/`: bindings **generati**, non modificarli a mano.
- `third_party/jlaffaye-ftp/`: copia di jlaffaye/ftp v0.2.4 (via `replace` in go.mod) con una sola patch in `parse.go`: i link MLSD di ProFTPD (`type=OS.unix=symlink` / `slink:`) diventano link. Per aggiornarla vedi il suo README.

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

- **Modifica remota**: se il sito ha `localPath`, la copia va in `localPath/<percorso relativo a remotePath>` e resta dopo la chiusura (fa da backup); se il file è fuori da `remotePath` o non c'è `localPath`, va in `~/Library/Caches/FTPort/edit/<id-sito>/…` e viene cancellata alla chiusura (il percorso remoto è ripulito come assoluto, quindi `..` non esce dalla cache; un `localPath` relativo viene ignorato). Se la copia locale esiste già ed è diversa da quella del server (e non è stata caricata da questa sessione), `Editor.Open` non la sovrascrive: restituisce `LOCAL_DIFFERS:{json}` e l'app chiede se aprire la copia locale (`mode` "local", caricata al primo salvataggio) o quella del server ("server"). Gli upload di uno stesso file sono in serie: un salvataggio durante un upload viene caricato subito dopo. Le sessioni sono indicizzate per percorso locale: se quella copia è già aperta per un altro sito o un altro file remoto (`localPath` condiviso tra siti), `Editor.Open` rifiuta (`otherOwner`) invece di caricarla nel posto sbagliato.
- **Primo collegamento**: se il sito non ha `localPath` e `backupAsked` è falso, compare un popup che propone `~/FTPort-backup/<cartella>/<sito>`. È facoltativo e viene mostrato una volta sola.
- `localPath` è anche la cartella proposta nella sincronizzazione.
- Siti `readOnly` / `noDelete`: rispettarli sia nell'app sia nella CLI. La CLI non può allentare le protezioni (`cliMayChange`: togliere readOnly/noDelete, attivare insecureTLS, cambiare host con password salvata, passare a FTP in chiaro) né eliminare siti protetti: si fa dall'app. `ftport import` applica gli stessi limiti ai siti già importati (`ApplyImport` con `check`); un sito reimportato con un altro host perde la password salvata.
- `localPath` con `~` viene espanso (`ExpandHome`) in `Store.Upsert`, `sites set`, backup e sync; la sync nell'app vuole una cartella locale assoluta.
- **File e cartelle**: un file non prende mai il posto di una cartella remota (`StoreFile`, `replaceAside` → `ErrIsDir`). Un elenco remoto che fallisce non vale come cartella vuota (`listOrMissing`: vuota solo se `Stat` dice che non esiste), né per "salta esistenti" né per i conflitti. Gli upload della coda usano `UploadInto`, che ricrea la cartella di destinazione se manca. I download scrivono in un temporaneo `sideBase` proprio (due download con lo stesso nome non si mescolano). I nomi temporanei restano entro 255 byte.
- **Link remoti a file**: `Stat` li segue (FTP: `SIZE`/`MDTM`); la sync confronta il file a cui puntano, non la lunghezza del link.
- **Eliminazioni**: `RemoveAll` usa `Lstat` e non segue mai i symlink (cancella il link, non la cartella a cui punta). I nomi elencati dal server con `/`, `.` o `..` vengono scartati in `guarded.List`.
- **Sync**: in discesa la cartella remota deve esistere (altrimenti errore, mai "elimina tutto"); un errore di `Stat` diverso da "non trovato" ferma il piano. Nell'app una sync con eliminazioni parte solo dopo l'anteprima e la coda si ferma se il nuovo piano elimina file non mostrati (`Job.Approved`, `UnapprovedDeletes`). L'anteprima elenca sempre tutte le eliminazioni, per prime; delle copie solo le prime 300. I file locali eliminati da una sync vanno nel Cestino (`MoveToTrash`, cgo + NSFileManager). `SyncStart` imposta `localPath` solo se è vuoto e la remota è `remotePath`; il dialogo propone come locale la cartella corrispondente a quella remota. I symlink (tutti quelli locali, quelli remoti verso cartelle) non vengono seguiti: `tree.links` li salta e protegge dalle eliminazioni ciò che sta allo stesso percorso dall'altra parte. Una cartella locale radice che è un link viene percorsa nel suo target (`EvalSymlinks`), altrimenti sembrerebbe vuota. Un percorso che è file da una parte e cartella dall'altra ferma il piano (`typeClash`). In discesa, su un disco del Mac che non distingue maiuscole (`caseInsensitive`, `_PC_CASE_SENSITIVE`), i nomi si confrontano come fa il disco (`foldName`): un rename sul server che cambia solo le maiuscole aggiorna la copia locale (e ne prende il nome) invece di cestinarla; due file remoti che diventerebbero uno solo fermano il piano. Un file locale che sparisce durante la scansione viene saltato.
- La CLI rifiuta le opzioni sconosciute; `sync --delete` senza `--dry-run` richiede `--yes`. Le opzioni booleane accettano `=true/false`: `--yes=false` non vale come `--yes`.
- **Caricamento sicuro**: file temporaneo + rinomina; per sostituire un file esistente ne copia prima i permessi (SFTP dal listing, FTP con MLST/STAT + `SITE CHMOD`). Se non si possono leggere o impostare, o il file è un link (modifica remota e `ftport write` usano `Lstat`), lo sovrascrive direttamente, cioè scrive nel file a cui punta. Se il server non rinomina sopra un file esistente, `replaceAside` sposta l'originale da parte, mette al suo posto il nuovo e lo ripristina se fallisce. Le copie temporanee e messe da parte (`sideName`) sono `.<nome>.ftport-part-<id16>.<ext>` / `.ftport-old-…`: estensione in fondo (un `.php` rimasto sul server viene eseguito, non mostrato come testo) e id non indovinabile; `excluded` le salta sempre, anche nel vecchio formato.
- **Modifica remota, altri casi**: le sessioni sono indicizzate da `editKey` (percorso con maiuscole e Unicode ripiegati se il disco non distingue maiuscole), così un salvataggio segnalato con il nome come sta sul disco trova la sua sessione. Ogni sessione ricorda `ServerOf` (protocollo, host, porta, utente) del sito: se il sito viene puntato altrove, i salvataggi non vengono caricati (errore "chiudi e riapri"). Se l'apertura fallisce (scrittura o editor) non resta nessuna sessione nascosta. Riaprire un file mentre un suo salvataggio è in caricamento non sovrascrive la copia locale. Senza editor scelto, i tipi che macOS eseguirebbe (`.command`, `.terminal`, `.jar`, `.py`, `.pkg`… vedi `riskyExt`) si aprono come testo.
- Chiudere una modifica remota la cui copia in cache ha modifiche non caricate non la cancella: `Editor.Close` restituisce il percorso e l'app lo mostra.
- Su FTP i link elencati da LIST vengono provati con `CWD`: se puntano a una cartella hanno `IsDir` (come su SFTP).
- Reimportare un sito (`ApplyImport`) mantiene le scelte fatte in FTPort: nome, cartella, `localPath`, permessi, fiducia, `disableEPSV`, e i campi lasciati vuoti dall'altro client.
- Import da FileZilla: il protocollo 0 ("TLS se disponibile") diventa FTPS esplicito, mai FTP in chiaro.
- Cambiare host o porta di un sito (`Store.Upsert`, `sites set`) azzera certificato e chiave host accettati.
- L'editor tiene aperta una connessione per sito per 60 secondi dopo l'ultimo uso (`Editor.withConn`); `App.dropConn` la chiude. Le connessioni tenute (browsing, editor, worker della coda) passano da `core.Refresh` prima di essere riusate: prendono subito readOnly/noDelete correnti e vengono rifatte se cambiano host, porta, utente o fiducia (anche se il sito è stato cambiato dalla CLI). Il numero di trasferimenti paralleli si applica subito (`Queue.SetWorkers`).
- Confronto date ("solo se diversi", sync): se il server FTP non elenca i secondi (MLSD) o non permette di impostare la data (MFMT), `ExactTimes` è falso e si ricarica solo un file locale più recente di quello remoto, altrimenti ogni sync ricaricherebbe tutto.
- Nuovo file, rinomina (app) e `ftport mv` (senza `--force`) non sovrascrivono mai un elemento esistente (`Exists` / `RenameTaken`: il nome esatto nell'elenco, altrimenti `Stat`; un errore non vale come "non esiste"; un rename che cambia solo le maiuscole è permesso).
- **Storico versioni** (`history.go`): repository bare in `DataDir/history/<id-sito>.git` (mai nella cartella locale), percorsi = percorsi remoti senza `/` iniziale. `Run` registra upload, download ed eliminazioni remote in un solo commit (`Opts.History` = evento; la coda e la CLI passano `sync-up`/`sync-down`) e, prima, in un commit `local` le copie nella cartella locale del sito (`editLocalPath`) che un download sta per sostituire con contenuto diverso. L'editor registra la versione del server all'apertura (`open`, più `local` se sostituisce una copia diversa) e ogni salvataggio caricato (`edit`). `RemoveAll` registra l'eliminazione (`removeAll` no: la sync raccoglie le sue), `RecordRename` sposta la storia dopo un rename (app e `ftport mv`), `ftport write` registra quello che ha inviato. I contenuti passano da `Capture` (i byte trasferiti, non il file riletto dopo). Niente commit se il contenuto non cambia; gli errori dello storico non fanno mai fallire un trasferimento (`OnHistoryError`: toast nell'app, stderr nella CLI). Impostazioni `history` (predefinito acceso), `historyMaxMB` (5), `historyExclude` (`DefaultHistoryExcludes`: media e archivi); per sito `noHistory`, che la CLI non può accendere (`cliMayChange`) e il reimport conserva. Eliminare un sito sposta il suo storico nel Cestino. Commit e messaggio: riepilogo, righe `A|M|D /percorso` (max 500, poi `+N`), `FTPort-Event: <evento>`; `HistoryLog` legge i file dal messaggio. Lock: mutex + flock su `ftport.lock` nel repository. Nell'app: "Cronologia…" su file/cartelle/siti e pulsante nella toolbar; ripristino = `HistoryRestore` (rispetta readOnly) registrato come `restore`.
- **Password**: quelle digitate senza "Salva nel Portachiavi" valgono solo per il server su cui sono state digitate (`sessSecret` con `ServerOf`). "Chiedi ogni volta" (`auth: ask`) non salva e non usa il Portachiavi: salvare il sito (app o `sites set auth=ask`) cancella la password salvata, `Connect` senza password restituisce `ErrNeedsSecret`, `sites set-password` rifiuta.
- **Reimport**: non riporta a FTP in chiaro un sito diventato FTPS/SFTP, e mantiene l'autenticazione `key`/`agent`/`ask` scelta in FTPort (con `ask` la password importata non viene salvata). FileZilla conta le lunghezze dei percorsi in caratteri.
- **CLI**: `Store.Find` con due siti con lo stesso "Cartella/Nome" è ambiguo. `ftport rm` rifiuta la radice del sito e ogni cartella che la contiene (`holdsRoot`). `sites set` accetta per i booleani solo valori on/off riconosciuti (`parseBool`) e per `auth` solo i tipi esistenti.
- **Sidebar**: un clic seleziona il sito, il doppio clic si collega (Modifica… è nel menu contestuale). Con un dialogo aperto Ctrl+Tab non cambia scheda.
- I download dell'app passano da `DownloadInto`: espande `~` e crea la cartella di destinazione se manca. I pulsanti dei dialoghi restano disabilitati mentre l'azione è in corso (niente doppio invio).
- `core/history_test.go` ha il `TestMain` del pacchetto: `HOME` e `FTPORT_HOME` temporanei per tutti i test.
- `core/mem_test.go` ha un `Client` in memoria (`memFS`) per testare trasferimenti, sync e modifica remota senza server; `core/robust_test.go` ha un server FTP finto e i test delle chiavi host.
- Un sito si identifica con id, `"Cartella/Nome"` o nome univoco (`Store.Find`).
- **Nomi in salita**: la sync up usa i nomi che il server ha già per gli stessi file (`serverNames`): stessa forma Unicode (NFD sul Mac, NFC sul server) o, se `Stat` conferma che il server non distingue le maiuscole, stesse lettere; le eliminazioni remote vengono prima degli upload. Upload e `UploadConflicts` usano lo stesso controllo (`caseTwin`). In discesa un rename che cambia solo le maiuscole si scarica anche a contenuto uguale ("nome cambiato sul server"); il download di una cartella su un disco che non distingue maiuscole si ferma se due nomi remoti diventerebbero uno.
- **SFTP**: i permessi di un file sostituito si copiano solo se `chmod` sul file esistente riesce, altrimenti lo sovrascrive direttamente; un `Chtimes` rifiutato rende falso `ExactTimes` della connessione; il modo elencato include setuid/setgid/sticky (`lsMode`). Con auth `key` e file chiave la password del sito (Portachiavi o digitata) è la passphrase della chiave, mai inviata come password di login; senza passphrase o con una sbagliata → `ErrNeedsSecret` con dettaglio, e l'app la chiede. I siti `key`/`agent` leggono comunque il Portachiavi.
- `Existing` (`Lstat`, che per un nome non elencato chiede a `Stat`) dice cosa sostituisce una scrittura: modifica remota, `ftport write` e ripristino si fermano se non riescono a saperlo, invece di trattarlo come nuovo.
- **Modifica remota, chiusura**: lo stesso file non si apre due volte con copie locali diverse (`otherOwner`). Chiudere una sessione con un upload in corso la mette in `orphans` finché non finisce: riaprire il file non prende la copia del server e i salvataggi della nuova sessione aspettano quell'upload.
- Coda: il contesto di un job nasce in `next()` insieme allo stato "running", così un Annulla subito dopo l'avvio non si perde. `LoadSettings` riporta al predefinito una `downloadDir` vuota o relativa.

## Convenzioni

- Commit in italiano, direttamente su `main` (nessuna PR), push su `origin` (`github.com/darksns/ftport`).
- Codice Go formattato con `gofmt`; commenti in inglese, testi UI in italiano.
- Se cambiano i comandi della CLI, aggiorna anche la skill `~/.claude/skills/ftport/SKILL.md`.
