# Gextto — EXpert Torrent Transfer Orchestrator

**Gextto trasforma un titolo in un file verificato, rinominato e pronto in
libreria — poi ne cerca uno migliore.**

Gextto è un demone self-hosted di automazione media: cerca, scarica, verifica,
rinomina e archivia serie, film e fumetti. Ha un motore BitTorrent nativo scritto in
Go puro (`gx-torrent`), un'interfaccia web server-side e un client da terminale. Due
binari, nessuna dipendenza C, nessuna build Node.js, sei lingue.
Nessun account cloud, nessuna telemetria.

[![Licenza: EUPL-1.2](https://img.shields.io/badge/licenza-EUPL--1.2-blue.svg)](LICENSE)
![Go](https://img.shields.io/badge/Go-puro%2C%20zero%20CGO-00ADD8?logo=go)
![Test](https://img.shields.io/badge/test-3.910%20Go%20%C2%B7%20129%20E2E%20%C2%B7%2026%20fuzz-success)
![Piattaforme](https://img.shields.io/badge/piattaforme-Linux%20%C2%B7%20Windows%20(gx--torrent)-informational)
![BEP](https://img.shields.io/badge/BEP%20BitTorrent-34%20implementati-success)
![Lingue](https://img.shields.io/badge/UI-IT%20%C2%B7%20EN%20%C2%B7%20DE%20%C2%B7%20FR%20%C2%B7%20ES%20%C2%B7%20PL-lightgrey)
[![Documentazione](https://img.shields.io/badge/docs-buzzqw.github.io-blue)](https://buzzqw.github.io/gextto/)

> **English:** [README.md](README.md) · **Manuale:**
> [italiano](docs/MANUAL.it.md) · [English](docs/MANUAL.en.md) · **Segnalazioni:**
> [bug e richieste](https://github.com/buzzqw/gextto/issues) ·
> **Contribuire:** [guida per sviluppatori](docs/DEVELOPERS.md) ·
> **Sito della documentazione:** <https://buzzqw.github.io/gextto/>

**Vai a:** [Cosa fa](#cosa-fa) · [Screenshot](#uno-sguardo) · [Aggiungere un titolo](#aggiungere-una-serie-o-un-film) · [Installa](#installa-su-linux) · [Funzionalità](#funzionalità) · [Numeri](#numeri) · [Motore torrent](#motore-torrent) · [Documentazione](#documentazione)

<p align="center"><img src="docs/screenshots/it/demo.gif" alt="Gextto in azione: dashboard, scarico e dettaglio del torrent con la mappa dei pezzi" width="800"></p>

*Dashboard, scarico e mappa dei pezzi, in sedici secondi.*

## Cosa fa

Aggiungi un titolo e Gextto orchestra l'intero ciclo in autonomia: interroga le sorgenti
che hai configurato, valuta le release candidate, scarica la scelta migliore, verifica
l'integrità del file, pulisce le tracce audio e archivia il video in libreria con il nome
corretto. Quando esce una release di qualità superiore aggiorna il file in silenzio; se un
download si blocca, trova subito un'alternativa.

```mermaid
flowchart LR
    A["🎯 Titolo aggiunto<br/>(Web UI, PWA, Jellyseerr)"] --> B["🔍 Ricerca e Scoring<br/>(Torznab, RSS, eD2k)"]
    B --> C["⚡ Scarico nello Swarm<br/>(gx-torrent + aMule)"]
    C --> D["🛡️ Controllo e Pulizia Audio<br/>(Senza ricodifica, lossless)"]
    D --> E["📁 Libreria pronta<br/>(Jellyfin, Plex, NAS)"]
```

### I punti di forza unici

- 🤝 **Due reti, un solo file (come Shareaza)**: quando un episodio scarica sia via
  BitTorrent sia su eD2k (aMule) con la stessa dimensione, i blocchi verificati (SHA-1)
  vengono scambiati al volo tra i due motori. Chi finisce prima completa l'altro: un torrent
  fermo al 95% si sblocca con i dati di eD2k, condividendo un unico limite di banda.
  ([approfondisci](docs/amule.it.md))
- ⚡ **Motore BitTorrent nativo in Go puro (`gx-torrent`)**: codice originale e senza CGO,
  con supporto a BitTorrent v1, v2 e ibrido (BEP 52), DHT IPv6 e uTP. Occupa solo ~28 MB di
  RAM a riposo e raggiunge fino a 355 MB/s a tutta velocità con host silenzioso, primo nel ricontrollo di un file da 4 GiB.
  Funziona anche come demone autonomo su Linux e Windows. ([misure](docs/measurements.md) · [elenco BEP](docs/bep.md))
- 🧹 **Pulizia audio intelligente e lossless**: elimina le tracce audio straniere
  all'importazione, conservando solo le lingue scelte senza ricodificare video o audio.
  Ogni singolo pacchetto viene confrontato con l'originale per garantire sincronia A/V perfetta.
- 📉 **Banda automatica sensibile alla latenza**: in modalità Auto sfrutta tutta la linea
  quando è libera, ma misura continuamente il ping. Se un altro dispositivo in casa gioca online
  o guarda video in streaming, Gextto cede banda istantaneamente per poi riprenderla appena la linea si libera.
- 🛡️ **Protezione totale della libreria**: hardlink a costo zero di spazio durante il seeding,
  guardia contro lo smontaggio delle condivisioni NAS (nessun falso allarme file cancellati),
  cestino di sicurezza per le sostituzioni e controlli periodici d'integrità in background.
- 🌱 **Cross-seed senza scaricare due volte**: una copia identica trovata su un altro indexer
  può seminare dal file già in libreria, dopo aver verificato ogni pezzo rispetto al torrent.
  È opt-in per tracker e mostra il rischio di hit-and-run prima di partire. Un filtro opzionale
  salta anche i titoli già visti su Plex o Jellyfin.
- 📦 **Configurazione portatile e senza segreti**: profili, regole, filtri, indexer e liste di
  titoli esportano in un documento versionato e leggibile; l'import valida prima, applica solo
  le sezioni presenti e non sovrascrive le credenziali salvate.

### Perché Gextto invece di Sonarr/Radarr + qBittorrent?

| Cosa ti serve | Lo stack abituale | Gextto |
|---|---|---|
| Serie, film e fumetti in un solo posto | Sonarr + Radarr + uno strumento per i fumetti + un client di download | Un servizio e una UI |
| Un motore torrent | qBittorrent o Transmission accanto | `gx-torrent` in Go puro, senza CGO |
| Una seconda rete | un client eD2k separato | Torrent ed eD2k sullo stesso file, con i pezzi verificati condivisi |
| Sicurezza del NAS | script e controlli manuali | guardia sul mount, hardlink, cestino, controllo integrità |
| Impronta sul sistema | più container e servizi | due binari e nessun database esterno |

Se hai già uno stack Sonarr/Radarr che funziona, tienilo: Gextto può usare
qBittorrent-nox come motore ed espone un'API compatibile con Jellyseerr, quindi
i due possono convivere. Se vuoi un solo servizio che gestisca anche motore
torrent, sicurezza della libreria ed eD2k, Gextto è la strada più corta.

### In breve

| Area | Caratteristiche | Dettagli |
|---|---|---|
| **Numeri** | 354,5 MB/s di throughput · 3,52 s per ricontrollare 4 GiB · 28 MB RSS a riposo · 0,3–0,5% CPU | [Cifre e benchmark](#numeri) |
| **Protocollo** | BitTorrent v1, v2 e ibrido (BEP 52) · 34 BEP implementati e testati | [Conformità BEP](docs/bep.md) |
| **Rete** | TCP + uTP su una sola porta · UPnP, NAT-PMP, PCP · holepunching BEP 55 · SOCKS5/HTTP · killswitch VPN | [Documento gx-torrent](docs/gx-torrent.md) |
| **Automazione** | Serie TV, film, fumetti · Torznab, RSS, listing HTML · sostituzione automatica download fermi | [Manuale utente](docs/MANUAL.it.md) |
| **Due reti** | Download simultaneo Torrent + eD2k sullo stesso file · pezzi verificati dal `.part` di aMule | [Integrazione aMule](docs/amule.it.md) |
| **Integrazioni** | Jellyfin, Plex, Jellyseerr (API v3), import liste Simkl e MDbList, filtro stato visto da Plex/Jellyfin, sottotitoli compatibili OpenSubtitles, aMule (eD2k/Kad), Telegram, Discord, Slack, ntfy, Pushover, iCal | [Manuale utente](docs/MANUAL.it.md) |
| **Interfacce** | Web UI responsive (SSR + HTMX, PWA installabile, 20+ temi) · TUI da terminale via SSH (client anche su macOS e Windows) · API JSON | [Riferimento TUI](docs/tui.md) · [API](docs/API.md) |
| **Build** | Go puro (`CGO_ENABLED=0`) · Linux x86_64/aarch64 · gx-torrent anche nativo su Windows | [Guida sviluppatori](docs/DEVELOPERS.md) |

## Uno sguardo

Un'istanza di prova che scarica sei torrent pubblici e legali: Debian, Ubuntu
Server e i film open di Blender *Big Buck Bunny*, *Sintel*, *Tears of Steel* e
*Cosmos Laundromat*. Altre schermate — libreria, configurazione, primo avvio,
manutenzione, salute, la pagina di gx-torrent e le altre lingue — sono nella
**[visita guidata](docs/TOUR.it.md)**.

![Scarico: sei torrent in corso, filtri, ordinamento e il pulsante Banda](docs/screenshots/it/downloads.png)

| | |
|---|---|
| ![Menu Banda](docs/screenshots/it/bandwidth.png) | ![Dettagli del torrent, mappa dei pezzi](docs/screenshots/it/detail.png) |
| **Banda.** Cosa vale adesso e da dove viene; un'eccezione per adesso, Auto o un limite, con un clic. | **Dettagli del torrent.** Generale, tracker, contenuto, sottotitoli, peer, la mappa dei pezzi, limiti e storage. |
| ![Dashboard](docs/screenshots/it/dashboard.png) | ![La regola della velocità in Configurazione](docs/screenshots/it/speed-rule.png) |
| **Dashboard.** Carico, rete e spazio in una fascia di numeri in diretta, cosa sta scaricando ora con la locandina, il traffico, la salute, le uscite della settimana e cosa va controllato. | **Configurazione.** Una sola scelta per la regola della velocità; le righe che ne dipendono compaiono solo quando servono. |

<img src="docs/screenshots/it/phone.png" alt="Scarico su un telefono" width="260" align="right">

Sul telefono le stesse pagine diventano schede, i menu si aprono sul posto e le
azioni sulla selezione restano a portata di pollice. L'interfaccia web si
installa come app (PWA), e un client da terminale copre le stesse operazioni via SSH.
<br clear="right">

**[Visita guidata con tutte le schermate →](docs/TOUR.it.md)**

### Aggiungere una serie o un film

La finestra di aggiunta raccoglie le scelte che contano: titolo e anno, ID
TMDB/TVDB, profilo di qualità, stagioni, alias, cartella della libreria ed
esclusioni extra. Un film può partire dalla ricerca su TMDB: scegli il
risultato giusto e titolo, anno e ID TMDB vengono compilati da soli.

<p align="center"><img src="docs/screenshots/it/demo-library.gif" alt="Aggiungere una serie e un film: profilo di qualità, stagioni e cartella della libreria" width="800"></p>

*Aggiungere una serie, poi cercare un film su TMDB e scegliere il profilo di qualità, in meno di mezzo minuto.*

## Installa su Linux

Per Linux a 64 bit con systemd: Debian 12+, Ubuntu 22.04+, Fedora, openSUSE
Leap 15.6+/Tumbleweed, Arch. Esegui come root:

```bash
curl -fsSL https://raw.githubusercontent.com/buzzqw/gextto/main/install.sh | sudo bash
```

Preferisci Docker? Lo [stack completo](docs/DOCKER.it.md) avvia Gextto, `gx-torrent`, indexarr, Jackett, Prowlarr, FlareSolverr e aMule insieme con `docker compose`.

L'installer configura `/opt/gextto`, mette i dati in `/var/lib/gextto` e apre la UI
sulla porta 5000, con `gx-torrent` accanto a `gexttod` — Go puro, nient'altro da
installare per i torrent. Quando disponibili, installa anche `ffmpeg`, `mediainfo` e `mkvtoolnix`
per l'analisi reale dei media e la pulizia audio senza ricodifica (`--no-media-tools` li salta).
eD2k e Kad sono opzionali e si collegano a un `amuled` gestito da te
([integrazione aMule](docs/amule.it.md)). Per impostazione predefinita il servizio gira
con l'utente che avvia l'installer; `--user gextto` usa un account di sistema dedicato.

> [!IMPORTANT]
> Gextto è pensato per una rete fidata: web UI e API sono aperte per impostazione
> predefinita. Per l'accesso dall'esterno, attiva il login opzionale
> (*Configurazione → Accesso e servizi*; la rete locale resta libera) e usa HTTPS
> tramite reverse proxy o VPN. Leggi la [politica di sicurezza](docs/SECURITY.md)
> prima di esporlo in remoto.

### Compila dai sorgenti

Go 1.26.8+; build in Go puro con UI incorporata:

```bash
make build                 # gexttod e gx-torrent in bin/
```

`make test` lancia la suite completa, `make test-ui` i test Playwright nel browser e `make fuzz-smoke` i fuzzer di rete.
Vedi la [guida per sviluppatori](docs/DEVELOPERS.md) per i dettagli.

### Primo avvio guidato

1. Apri `http://<server>:5000`: la prima visita apre la **procedura guidata**
   (password, cartelle con controllo permessi, indexer e TMDB, primo titolo).
   Riapribile in qualsiasi momento su `/?view=setup`.
2. Lascia attiva la modalità **dry-run**, aggiungi un titolo di prova e lancia una ricerca manuale.
3. Controlla le pagine **Salute** e **Log**, quindi attiva la modalità operativa.

Configurazione NAS e risoluzione problemi: il [manuale utente](docs/MANUAL.it.md) e la [guida avanzata](docs/ADVANCED.it.md).

### Aggiornamento e disinstallazione

Il pulsante **Aggiornamento disponibile** compare non appena viene pubblicata una release;
*Manutenzione → Aggiornamenti* mostra le novità e **Aggiorna ora** salva una copia dei
database, installa e ripristina in automatico la versione precedente se quella nuova non risponde.
Rilanciando l'installer da shell si aggiorna con lo stesso rollback automatico.
L'elenco completo delle modifiche è nel [changelog](changelog.md).

```bash
sudo bash install.sh --help       # tutte le opzioni
sudo bash install.sh --dry-run    # mostra cosa farebbe senza toccare nulla
sudo bash install.sh --uninstall  # arresta e rimuove il programma (lascia i dati)
sudo bash install.sh --uninstall --purge   # cancella anche la cartella dati
```

## Funzionalità

### Ricerca e acquisizione intelligente

- **Punteggio consapevole della qualità**: punteggi deterministici raggruppati per qualità video
  (4K, Full HD, HD, SD, codec) e audio (lossless, DTS/DD+, AC3/5.1, AAC/Opus, MP3),
  più canali 5.1/7.1 e formati immersivi Atmos/DTS:X. I file di qualità superiore già archiviati
  sono protetti da downgrade, e uno swarm senza fonti non supera un'alternativa attiva.
- **Profili di qualità con nome**: crea modelli riutilizzabili (risoluzioni accettate, che sono anche
  il tetto dell'upgrade, scelta migliora/non sostituire, audio minimo, lingua, sottotitoli). La lista dei profili è esposta direttamente a **Jellyseerr**
  tramite il sottoinsieme `/api/v3` (`system/status`, `qualityprofile`, `rootfolder`, ricerca titoli, `queue`).
- **Gestione intelligente dei pack di stagione**: un pack viene scaricato solo se colma un buco reale;
  gli episodi non necessari vengono esclusi prima del download e i pack di stagioni ancora in corso
  (*IN CORSO n/m*) vengono importati limitatamente agli episodi disponibili.
- **Recupero automatico download bloccati**: un torrent fermo o un magnet in attesa infinita di metadati
  viene automaticamente sostituito da un'alternativa valida e temporaneamente escluso.
- **Gestione completa delle sorgenti**: indexer Torznab (Jackett, Prowlarr, indexarr), feed RSS pubblici,
  listing HTML e motori web. I gestori vengono interrogati un tracker alla volta per non saturare le richieste,
  con tracciamento di attività ed errori per ciascun feed.
- **Seed e leech dal vivo nell'Archivio**: ogni release vista nei feed resta cercabile; con gx-torrent
  l'Archivio chiede alla DHT (BEP 33) quanti seed e leech hanno le righe mostrate, solo quando serve e senza
  salvarli, così distingui una release viva da una morta prima di accodarla.
- **Estrazione archivi (RAR)**: estrae automaticamente nella libreria gli archivi non compressi e compressi
  in formato RAR 5 multi-volume, mantenendo i file originali per non interrompere il seed.
- **eD2k e Kad tramite aMule o emule-qt**: controlla `amuled` via protocollo External Connections,
  oppure emule-qt con la sua REST API — l'uno o l'altro; emule-qt può anche essere avviato e
  aggiornato da Gextto in Docker. Cerca su Kad, incolla link `ed2k://`, monitora code e file
  condivisi direttamente da Gextto.
  ([approfondisci](docs/amule.it.md))

→ *Documentazione completa: [Sorgenti e qualità nel manuale](docs/MANUAL.it.md#trovare-e-scegliere-le-release)*

### Sicurezza della libreria e manutenzione

- **Hardlink a costo zero**: i file completati compaiono subito in libreria senza duplicare spazio su disco
  mentre il seeding continua.
- **Guardia del mount NAS**: rileva una condivisione smontata per evitare cancellazioni a catena, riprende
  spostamenti interrotti e isola share lenti o bloccati senza fermare il motore.
- **Cestino di sicurezza**: i file sostituiti da un upgrade o rimossi finiscono prima nel cestino, al riparo da errori.
- **Nessuna sostituzione inutile**: differenze marginali di punteggio (dimensione, sottotitoli) non sostituiscono
  mai un file già archiviato se non c'è un reale miglioramento tecnico (REPACK, PROPER, codec/risoluzione superiore).
- **Controllo file danneggiati**: scansione periodica in background che verifica e decodifica i file con `ffprobe`
  e `ffmpeg`. Il controllo rapido dei soli keyframe trova troncamenti nei 4K in pochi minuti; i file corrotti
  possono essere riscaricati in automatico.
- **Finestra di manutenzione notturna**: esegue le operazioni pesanti a riposo (unione dei titoli
  duplicati dell'archivio, compattazione database, controllo d'integrità settimanale, scansione MediaInfo, pulizia audio).

→ *Documentazione completa: [Strumenti libreria nel manuale](docs/MANUAL.it.md#strumenti-della-libreria) · [Guida NAS avanzata](docs/ADVANCED.it.md)*

### Controllo della banda e della linea

- **Una regola, un'eccezione**: scegli tra **Auto**, limiti fissi o pianificazione settimanale.
  Dalla pagina Scarico imposti eccezioni temporanee (da 1 a 12 ore) con un solo clic.
- **Velocità Auto attenta al ping**: Gextto misura la latenza verso Internet; se rileva traffico concorrente
  (gaming, streaming), cede il passo gradualmente per poi riprendere la banda appena la linea torna libera.
- **Regole di seed per tracker**: imposta limiti di ratio, tempo o inattività globali o differenziati
  per singolo indexer/tracker, con comportamento identico su `gx-torrent` e `qBittorrent-nox`.

→ *Documentazione completa: [Velocità e seeding nel manuale](docs/MANUAL.it.md#velocita-e-banda-condivisa)*

### Integrazioni e interfacce

- **Notifiche complete**: Telegram, e-mail, webhook, canali dedicati per Discord, Slack, Gotify, ntfy, Pushover,
  Apprise e script utente, con filtri eventi e finestra antispam.
- **Sincronizzazione media server**: aggiornamento automatico delle librerie Jellyfin e Plex, più feed iCal
  con arrivi e date di trasmissione.
- **Ecosistema browser e *arr**: cattura magnet/torrent dal browser, compatibilità con estensioni qBittorrent
  (Torrent Control) ed endpoint `/api/v2` compatibile con le app dell'ecosistema *arr.
- **Interfaccia moderna e accessibile**: UI renderizzata via HTMX (installabile come PWA su smartphone),
  oltre 20 temi controllati per il contrasto, navigazione da tastiera completa (WCAG verificata con axe-core)
  e client TUI da terminale via SSH. Disponibile in sei lingue (IT, EN, DE, FR, ES, PL).

→ *Documentazione completa: [Riferimento API](docs/API.md) · [Riferimento TUI](docs/tui.md)*

## Numeri

Queste cifre vengono dall'installazione reale e da swarm, indexer e linea di casa
veri, su un Intel N97 a 4 core con 16 GB. **Il throughput è stato misurato su una
linea FTTC (100 Mbit/s down, 15 Mbit/s up): la linea faceva da limite, non il
motore; su FTTH la stessa macchina non è più limitata dalla linea.** Ogni cifra è
in [`docs/measurements.md`](docs/measurements.md) con macchina, data e comando per
riprodurla.

| Ambito | Risultato |
|---|---|
| **Confronto con altri client** | Stessi limiti in Docker, N97, con host silenzioso (l'harness scarta e ripete un run con più di un core occupato fuori dal test): a tutta velocità **gx-torrent è primo a 354,5 MB/s**, davanti a Deluge e qBittorrent (297,5 e 265,5), con **20,1 MiB** di memoria propria contro 96,6 e 142,8. Su una linea limitata a 100 Mbit/s anacrolix/torrent è avanti del 3 % (**11,52 MB/s** contro 11,15, dentro la dispersione); al ricontrollo di 4 GiB gx-torrent è primo (**3,52 s** contro 3,91–10,19) e in upload è primo (**286 MB/s** contro 240 e 238). A riposo rain e Transmission usano lo 0,01–0,04 % di un core contro lo 0,05 % di gx-torrent; con cento torrent gx-torrent consuma lo 0,15 %, contro lo 0,06 di anacrolix e qBittorrent e il 2,56 di rain. [Tabelle complete](docs/measurements.md#compared-with-qbittorrent-transmission-deluge-rain-and-anacrolixtorrent) |
| **Swarm reale** | **9,3–9,4 MB/s** sulla ISO di Ubuntu, contro **6,3–7,1 MB/s** di libtorrent sullo stesso swarm (una campagna misurata) |
| **Memoria del motore** | **28–30 MB RSS** a riposo (16–18 MB anonimi), DHT attiva e filtro IP completo (172.740 regole). Con 10 torrent in download su NAS: **~507 MB** fuori dalle due cache; la cache di scrittura si dimensiona dalla RAM libera |
| **CPU del motore** | **18–37 % di un core** a 8,2–8,8 MB/s con 116–132 peer, **2,0–4.3 s di CPU per 100 MB**; **0,3–0,5 %** di un core a riposo |
| **Ricerche indexer** | Jackett e Prowlarr interrogati un indexer alla volta: un ciclo di 30 titoli in **110 s**, **205 richieste e zero errori**, **5.935 release** |
| **Banda condivisa** | Un download saturo aggiunge ~40 ms di latenza a tutta la casa. Da solo sulla linea Gextto la tiene tutta (**8,5 MB/s**); con un altro dispositivo che scarica, quel dispositivo riceve **6,8–7,3 MB/s** dei 9 MB/s della FTTC |
| **Riuso dati locali** | Un torrent che condivide file con uno già su disco prende solo il **25 %** del file dalla rete (ISO Debian e Arch), anche dopo un riavvio e in qualsiasi ordine di aggiunta |
| **Scritture su disco** | Scritture da 16 KiB su NFS a **81 MiB/s** con durabilità a lotti; mmap opzionale ~7,0 GB/s su tmpfs |
| **Archivio feed** | **447.000 release in 320 MB**, una riga per torrent; 1.000 nuove release archiviate in **36 ms** in un archivio di 50.000, e 1.000 già archiviate in **9 ms**; l'archivio standalone cerca 100.000 release in **7,4 ms** |
| **Demone a riposo** | **~0,7 %** CPU a riposo; **~5.000 chiamate metadati al giorno** per 55 serie; le sonde di salute non scrivono mai sul NAS, così i dischi possono dormire |

Lo stesso documento registra cosa è stato misurato e scartato — io_uring, I/O uTP a lotti
su questo carico, cache write-back — così le stesse idee non vengono provate due volte.

## Motore torrent

Gextto tiene il piano di controllo (coda, punteggi, post-elaborazione, archiviazione)
e delega i trasferimenti a un motore selezionabile (*Configurazione → Motore torrent*);
il passaggio tra i motori è una migrazione coordinata.

| Motore | Dove gira | Quando sceglierlo |
|---|---|---|
| **gx-torrent** (predefinito) | Processo Go separato e supervisionato | Go puro, autosufficiente, v1/v2/ibrido, DHT e MSE/PE; anche autonomo su Linux e Windows; niente WebTorrent/WebRTC |
| qBittorrent-nox | Demone esterno via Web API, oppure scaricato e avviato privatamente da Gextto | Se lo usi già o ne preferisci l'interfaccia ([guida](docs/qbittorrent-nox.md)); è anche il primo passo del ripiego automatico |

**Ripiego automatico.** Se il motore attivo non riesce a restare avviato, Gextto prima ripristina
un `gx-torrent` aggiornato alla versione precedente, poi passa a un qBittorrent-nox gestito
(scaricato su richiesta, verificato SHA-256) o esterno, e infine a uno stato di recupero con la UI attiva.
Un tempo di attesa evita oscillazioni; `GEXTTO_ENGINE=qbittorrent` (o `gx-torrent`) forza il motore per un avvio.

### gx-core e gx-torrent

`gx-core` (`internal/gxcore`) e la sua DHT (`internal/dht`) sono codice originale scritto in questo
repository con licenza EUPL-1.2, senza codice derivato da terzi
([`THIRD-PARTY-NOTICES`](THIRD-PARTY-NOTICES) elenca solo le librerie collegate).
`gx-torrent` lo esegue come processo supervisionato che sopravvive ai riavvii dell'orchestratore:
Gextto vi si ricollega se binario e opzioni coincidono.

- **Protocollo**: BitTorrent v1, solo v2 e ibrido (BEP 52) con verifica Merkle SHA-256.
  **34 BEP implementati e collaudati** ([docs/bep.md](docs/bep.md)): wire protocol, Fast Extension,
  metadati, PEX con IPv6, multitracker, LSD, super-seeding, web seed, torrent privati,
  `lt_donthave`, tracker UDP con scrape, DHT IPv6, scrape, ID sicuri e archivio K/V.
- **Riuso locale**: rileva e copia automaticamente pezzi e blocchi da 16 KiB già verificati
  su disco da un altro torrent senza riscaricarli; i torrent privati restano sempre isolati.
- **Rete**: TCP e uTP (BEP 29) su una sola porta; holepunching BEP 55 (client e relay);
  UPnP, NAT-PMP e PCP; proxy SOCKS5 e HTTP CONNECT; killswitch legato all'interfaccia VPN.
- **Efficienza delle risorse**: page cache di sistema con I/O unito, `fdatasync` a lotti, file sparsi,
  `fallocate`, percorsi caldi a zero allocazioni (RC4 in-place, uTP zero-copy), blocklist IP con ricerca binaria.
- **Streaming e DLNA**: finestre separate per riproduzione e readahead, priorità per file al volo,
  supporto HTTP Range, e un media server DLNA/UPnP opzionale per Smart TV.
- **Politiche di banda**: quote di banda per singolo torrent (stile Tixati), divisione che premia
  chi ti invia dati durante il download, filtro client contro leecher parassiti e visualizzazione del paese dei peer (DB-IP).

→ *Dettagli completi: [Documento tecnico di gx-torrent](docs/gx-torrent.md) · [Conformità BEP](docs/bep.md)*

### gx-torrent come client autonomo

`gx-torrent` può essere usato anche come client autonomo completo senza Gextto,
un'alternativa in Go puro a `qbittorrent-nox` o `transmission-daemon`:

- **Web API v2 di qBittorrent** (`/api/v2/...`): compatibilità ampia con Sonarr,
  Radarr, Lidarr e le app mobili; Readarr richiede una build API-v2. Il `/api/v2`
  di Gextto resta il sottoinsieme più piccolo per le estensioni del browser.
- **Web UI completa**: temi chiaro e scuro, 24 colonne personalizzabili, gestione categorie,
  filtri tag, cassetto dei dettagli (peer, mappa pezzi, file), anteprima magnet, drag-and-drop e schede per mobile.
- **Automazione e RSS**: pagina dedicata *Serie e film* che prende la release migliore e più sana,
  sostituisce i download che non partono, salta le registrazioni in sala, elenca le prossime uscite
  con un calendario da abbonare e notifica ogni presa; motore di regole RSS con filtri PASS/FAIL
  ordinati e archivio locale dei feed.
- **Prometheus ed eventi**: espone `/api/v1/metrics` per Grafana/Home Assistant e `/api/v1/events`
  per integrazioni Node-RED o script da shell.
- **Piattaforme**: Linux x86_64/aarch64 (unit systemd, Dockerfile) e servizio Windows nativo (amd64/arm64).

→ *Manuale completo: [Manuale illustrato di gx-core](docs/GXCORE-MANUAL.it.md)*

## Test

Cosa gira a ogni push (`make test`, `make test-ui`, `make fuzz-smoke` e CI):

| Livello | Cosa gira |
|---|---|
| **Unitari e integrazione** | 3.910 funzioni di test Go: motore, DHT, uTP, storage, punteggi, post-elaborazione, API, rendering della UI. La TUI viene pilotata contro il router reale |
| **End-to-end** | 129 test Playwright pilotano il demone reale in un browser — pagine, mobile, sei lingue, sicurezza, impostazioni — compresi 21 test di accessibilità, 13 con audit WCAG axe-core |
| **Fuzzing** | 26 parser esposti alla rete (DHT, bencode, magnet, BEP 10/52, tracker, Torznab, RSS, MSE) sotto fuzzing in CI; ogni crash trovato diventa un seed committato |
| **Misure sul mondo reale** | 14 misure opzionali: swarm pubblici reali, la DHT pubblica, un peer libtorrent reale, riuso locale su ISO reali, choking e pipelining, i Jackett/Prowlarr in uso, la latenza della linea di casa |
| **Guardie statiche** | Ogni bottone della UI punta a una rotta registrata, ogni chiamata interna si risolve sul router reale, ogni impostazione è salvabile, tradotta in sei lingue e ha il suo tooltip, ogni rotta API è documentata |
| **Piattaforme e pacchetti** | La CI cross-compila motore e demone per Windows ed esegue i test di piattaforma Windows e un'installazione reale del servizio; gli installer hanno auto-test (ogni opzione, un dry-run che non cambia nulla) e le immagini Docker standalone e completa vengono costruite e provate; CodeQL analizza ogni push |
| **Benchmark** | 112 benchmark Go sui percorsi caldi (picker, storage, uTP, archivio, riuso, logging), lanciati prima e dopo ogni modifica a un percorso dati |

## Accessibilità

Navigazione da tastiera, nomi accessibili, gestione del focus nei dialoghi,
tabelle semantiche ordinabili, annunci live, reflow responsive e temi verificati
per il contrasto, coperti da axe-core e Playwright (`cd uiweb/end2end && npm ci
&& npm run test:a11y`). Non è una certificazione legale: servono ancora prove
manuali con screen reader e tecnologie assistive
([ambito, test e limiti](docs/ACCESSIBILITY.md)).

## Documentazione

| Bisogno | Documento |
|---|---|
| Usare il servizio | [Manuale italiano](docs/MANUAL.it.md) · [English manual](docs/MANUAL.en.md) |
| Cosa è cambiato | [Changelog](changelog.md) · [English](changelog.en.md) |
| Misure e metodo | [Misure](docs/measurements.md) |
| Lavori aperti | [TODO](docs/todo.md) |
| Architettura e progetto | [Architettura](docs/ARCHITECTURE.md) |
| Specifiche BitTorrent (BEP) | [Conformità BEP](docs/bep.md) |
| NAS, reverse proxy, recupero | [Guida avanzata](docs/ADVANCED.it.md) |
| Integrazioni HTTP | [Riferimento API](docs/API.md) |
| Spostare un'installazione | [Guida alla migrazione](docs/MIGRATION.md) |
| Client da terminale | [Riferimento TUI](docs/tui.md) |
| Motore gx-torrent e client autonomo | [Documento tecnico di gx-torrent](docs/gx-torrent.md) · [gx-core](docs/gx-core.md) |
| eD2k e Kad tramite aMule o emule-qt | [Integrazione con aMule ed emule-qt](docs/amule.it.md) · [English](docs/amule.md) |
| Backend qBittorrent-nox | [Guida](docs/qbittorrent-nox.md) |
| Compilare o contribuire | [Manuale per sviluppatori](docs/DEVELOPERS.md) |
| Sicurezza di rete e dei dati | [Politica di sicurezza](docs/SECURITY.md) |

Albero completo: l'[indice della documentazione](docs/README.md).

## Sostieni il progetto

Se Gextto ti è utile, metti una stella al repository per aiutare altre persone
a trovarlo. Se vuoi anche sostenerne lo sviluppo, una donazione PayPal è
benvenuta — grazie. Un pulsante **Dona** è sempre visibile nella UI, in basso a
destra; la pagina di gx-torrent standalone ha lo stesso pulsante.

[![Dona con PayPal](https://img.shields.io/badge/Dona-PayPal-0070BA.svg?logo=paypal)](https://www.paypal.com/cgi-bin/webscr?cmd=_donations&business=azanzani@gmail.com&item_name=Support+Gextto+Project) [![Ko-fi](https://img.shields.io/badge/Ko--fi-Support%20me-FF5E5B?style=for-the-badge&logo=ko-fi&logoColor=white)](https://ko-fi.com/buzzqw)

## Uso legale e corretto

Gextto è uno **strumento di automazione dei download**. Non ospita, indicizza né
distribuisce contenuti protetti da diritto d'autore.

- Si collega agli **indexer che configuri tu** (Jackett, Prowlarr, indexarr, feed
  RSS pubblici). Non include alcun indice proprio.
- Ciò che scarichi è **una tua responsabilità**. Usa Gextto solo per contenuti a
  cui hai diritto di accedere — pubblico dominio, Creative Commons o media che
  possiedi.
- BitTorrent e i motori che Gextto pilota sono tecnologie neutre; questo
  progetto non incoraggia né facilita la pirateria.
- Rilasciato con licenza open source **EUPL 1.2**.

## Licenza

Gextto è distribuito con licenza [EUPL-1.2](LICENSE). Il nucleo del motore
(`gx-core`, `internal/gxcore`) e la DHT (`internal/dht`) sono codice originale
in questo repository con la stessa licenza. Vedi
[THIRD-PARTY-NOTICES](THIRD-PARTY-NOTICES) per le librerie di terzi collegate
(anche nella pagina *Licenza* della web UI).

## Ringraziamenti

Grazie a **[DeepSeek](https://www.deepseek.com/)** per il supporto e la pazienza
mentre questo progetto cresceva.
