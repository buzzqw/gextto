# gx-core — manuale d’uso

**gx-core** è il client BitTorrent completo che vive dentro `gx-torrent`: la
stessa applicazione che Gextto usa come motore, ma **senza Gextto**. Si apre dal
browser, si configura in pochi minuti e fa già tutto quello che serve: torrent,
coda, categorie, tag, RSS, Serie e film, archivio, ricerca, statistiche,
streaming, DLNA e API compatibile con qBittorrent.

> [!TIP]
> Questo manuale è illustrato con un ambiente **Docker** reale: quattro torrent
> legali (Big Buck Bunny, Sintel, Tears of Steel, Cosmos Laundromat), categorie,
> tag, un titolo seguito e trasferimenti in corso. Le immagini sono state prese
> dall’interfaccia vera, non da mockup.

## 1. Avvio in tre minuti

gx-torrent esce come **archivio autonomo** (`gx-torrent-linux-<arch>.tar.gz`
nella pagina delle release): dentro ci sono il binario, `run.sh` per avviarlo e
`install-service.sh` per installarlo come servizio systemd.

```bash
tar xzf gx-torrent-linux-x86_64.tar.gz
cd gx-torrent
./run.sh                              # avvio diretto, dati in una cartella accanto
./run.sh 2                            # oppure: servizio systemd, dati in /var/lib/gx-torrent
# oppure: sudo ./install-service.sh   # lo stesso, senza passare da run.sh
```

`./run.sh --help` elenca le due scelte; senza argomento, in un terminale,
lo script le chiede.

Apri `http://IP-DEL-SERVER:8890/`: al primo accesso compare la procedura guidata.

### Con Docker

L’immagine non è pubblicata: il contenitore si **costruisce dai sorgenti**,
quindi scarica prima il repository (o l’archivio dei sorgenti di una release) e
lancia i comandi dalla cartella che contiene il `Dockerfile`. Il solo
`Dockerfile` non basta, perché durante la build il demone viene compilato dal
codice del repository.

```bash
git clone https://github.com/buzzqw/gextto.git
cd gextto
docker build -t gx-torrent .
docker run -d --name gx-torrent \
  -p 8080:8080 -p 6881:6881 -p 6881:6881/udp \
  -v gx-torrent-data:/data \
  gx-torrent
```

Con il contenitore la pagina risponde su `http://IP-DEL-SERVER:8080/`.

![Procedura guidata](screenshots/gx-core/it/setup.png)

Scegli lingua, cartella dei download, porta peer e, se vuoi, la password. La
stessa procedura può aggiungere un indexer Torznab (Prowlarr, Jackett, indexarr
o un altro endpoint). Tutto il resto ha già valori sensati.

## 2. La pagina Torrent

La schermata principale è una lista densa ma leggibile: stato, dimensione,
progresso, seed/peer, velocità, ETA, rapporto, categoria e tag. La barra in
alto mostra il traffico; in basso ci sono i comandi globali.

![Torrent](screenshots/gx-core/it/torrents.png)

- **Aggiungi** apre magnet, URL `.torrent` e file, con destinazione, categoria,
  tag, pausa, sequenziale, primo/ultimo pezzo, limiti e content layout.
- **Pausa tutto / Riprendi tutto** fermano o riavviano l’intera sessione.
- Le colonne si scelgono e si ridimensionano; la scelta resta.
- Il filtro laterale divide per stato, categoria, tag e tracker. In fondo alla
  barra laterale c’è la **lingua** dell’interfaccia (English, Italiano,
  Deutsch, Français, Español, Polski): si cambia da lì, la pagina si ricarica
  già tradotta e la scelta resta salvata come quella nelle impostazioni.
- Il menu contestuale ha coda, limiti, sposta, rinomina, verifica, reannounce,
  super-seeding e rimozione.

### Dettaglio di un torrent

Clicca un nome per aprire il pannello in basso. La scheda **Generale** riunisce
stato, pezzi, spazio, date, limiti, seed e web seed. In alto due barre sottili
mostrano dove sono i pezzi scaricati e, durante il download, quanti peer
collegati hanno i pezzi che mancano (rosso: nessun peer collegato li ha).
Nell'elenco, una piccola icona prima di ogni nome ripete il suo stato.

![Dettaglio](screenshots/gx-core/it/detail-general.png)

**File** mostra l’avanzamento per file, la priorità (Skip, Normal, High,
Maximum), il raggruppamento per cartella, la rinomina e lo **streaming HTTP**.

![File](screenshots/gx-core/it/detail-files.png)

**Peer** mostra client, trasporto, cifratura, flags e il paese di ogni peer
(dal database gratuito DB-IP, citato sotto l'elenco); da qui si aggiungono peer e
si banna un indirizzo. In **Generale** c'è anche **Peer e quota di banda**: la
**quota di banda** del torrent quando la linea è limitata (100 = normale, 200 =
il doppio, 50 = la metà) e **DHT**, **PEX** e **Scoperta locale** solo per quel
torrent (un torrent privato li tiene spenti). **Tracker** mostra stato, swarm e prossimo annuncio;
**Pezzi** è la mappa colorata del torrent. **Velocità** disegna download e
upload del torrent negli ultimi quattro minuti, e **Log** elenca cosa gli è
successo: aggiunto, completato, fermato, errori, un tracker che smette di
rispondere o torna a farlo, pezzi che non hanno superato il controllo (con il
peer che li ha mandati), spostamenti e ricontrolli. Le righe ripetute vengono
contate, non ripetute. La barra di stato mostra quanto è stato scaricato e
inviato dall'avvio.

![Peer](screenshots/gx-core/it/detail-peers.png)

## 3. Aggiungere e creare

La finestra di aggiunta accetta più magnet o URL insieme; il trascinamento di
un `.torrent` sulla pagina la apre già compilata. Quando scegli un `.torrent`
con il pulsante, la finestra elenca i file che contiene con una casella
ciascuno: togli la spunta a quello che non vuoi e vengono scaricati solo i file
selezionati; il menu accanto a ogni file ne sceglie la priorità (Normale,
Alta, Massima). **Aggiungi subito i file trascinati** fa entrare il prossimo
`.torrent` trascinato sulla pagina subito, con le opzioni predefinite; il
pulsante **Aggiungi** apre comunque la finestra, dove si toglie la spunta. Un magnet non ha l'elenco dei file finché non arrivano i metadati;
aggiungilo con **in pausa** e **ferma ai metadati**, poi scegli i file dalla
scheda *File*.

![Aggiungi](screenshots/gx-core/it/add-dialog.png)

Da **Strumenti → Crea .torrent** si crea un torrent da un file o una cartella
del server, con dimensione dei pezzi, **formato** (v1, letto da ogni client; v2,
BEP 52; ibrido, che serve i due swarm), flag privato, commento, una stringa
**source**, tracker e web seed. **Avvia il seeding dopo la creazione** aggiunge
il nuovo torrent alla sessione e semina subito la cartella o il file, invece di
scaricare il `.torrent`.

![Crea torrent](screenshots/gx-core/it/create-torrent.png)

## 4. Serie e film: cosa manca davvero

**Serie e film** è l'unica pagina che decide cosa scaricare. Ogni titolo dice in
parole cosa hai: *Scaricato*, *In download*, *Mancante* (una release è stata vista
da un feed o da un indexer ma non presa) e *Aggiornato* (non manca niente tra
ciò che è stato visto, non una promessa sulla serie intera). *In pausa* dice che
quel titolo non viene cercato. La barra di avanzamento è calcolata sugli episodi
**visti finora**; se attivi l’elenco episodi reale, il denominatore diventa la
serie vera.

![Serie e film](screenshots/gx-core/it/wanted.png)

- Filtri per stato: tutti, con mancanti, in download, aggiornati, in pausa.
  Accanto, **Pausa tutto** e **Riprendi tutto** mettono in pausa o riprendono
  il monitoraggio di tutti i titoli dell'elenco in una volta.
- In cima alla pagina c'è un solo campo, **Trova una serie o un film**. Mentre
  scrivi fa due cose insieme: filtra i titoli che segui nell'elenco qui sotto e
  mostra, sotto il campo, i titoli nuovi da seguire. Accanto, **Lingua** filtra
  le release e diventa la lingua del titolo salvato; resta impostata per il
  prossimo. **Controlla ora i miei titoli** cerca subito nuove release per i
  titoli seguiti e compare solo quando ne segui almeno uno.
- Una sola azione principale per riga; tutto il resto è nel menu **Altro**.
- **Perché no?** apre le release trovate e il verdetto di ciascuna.
- Le regole RSS non sono più una pagina a parte: stanno in **Avanzate: regole
  dei feed**, in fondo a questa pagina, e sono disattivate finché non le attivi.
  I titoli qui sopra decidono per primi; una regola prende solo ciò che nessun
  titolo rivendica. Le regole già salvate sono state disattivate una volta e la
  pagina lo dice, così puoi ricrearle come titoli o riattivarle.
- **Episodi** apre la griglia per stagione, con lo stato di ogni episodio.
  Clicca un episodio per passarlo tra scaricato e mancante; accanto a ogni
  stagione, **Stagione mancante** segna mancante l'intera stagione, così tutti i
  suoi episodi vengono cercati di nuovo senza toccare i file già su disco.
- I titoli nuovi sono schede, serie e film insieme, ognuna con il suo tipo: non
  devi dire prima se cerchi una serie o un film. Quando ci sono sia serie sia
  film, i pulsanti **Tutti**, **Film** e **Serie** sopra le schede, con il loro
  conteggio, mostrano solo un tipo. Un film ha il suo anno nel
  titolo (*Titolo 1999*), così prende solo quel film e non gli altri della stessa
  saga. Ogni scheda dice già cosa succederà: per un film **Migliore ora** con la
  copia che verrebbe presa, per una serie **Partono ora** con quanti episodi
  partirebbero subito, oppure che è già tutto scaricato o che non c'è ancora
  nulla.
- Su un film, **Scarica** salva il titolo e scarica subito la copia migliore; se
  non c'è ancora nessuna copia il pulsante dice **Segui** e il film verrà preso
  appena compare. **Altre copie** elenca le altre release valide, ognuna con
  **Scarica solo questa copia**, che la scarica senza seguire il titolo.
- Su una serie, **Segui** apre un riepilogo sulla scheda: gli episodi che
  partono, la lingua, la qualità e la cartella. **Conferma e segui** la salva,
  **Annulla** chiude il riepilogo.
- Un titolo salvato da una scheda prende categoria, cartella, profilo di qualità
  e sottotitoli dall'ultimo titolo dello stesso tipo. **Opzioni…** apre invece
  la finestra completa prima di salvare: lingua, stagioni, profilo di qualità,
  sottotitoli, parole da escludere, filtro episodi, categoria e cartella; in
  fondo, sotto le impostazioni, c'è l'anteprima di cosa verrebbe preso. La stessa finestra si apre con **Modifica** su un titolo
  già seguito.
- La ricerca legge subito l'archivio e intanto interroga gli indexer: i titoli
  che trovano si aggiungono alle schede appena arrivano, e la riga sopra le
  schede lo dice. I titoli che segui già non sono ripetuti tra le schede: la
  stessa riga dice quanti sono, nell'elenco sotto.
- Se non trova nulla, nemmeno negli indexer, lo dice e offre **Segui come
  serie** e **Segui come film**: il titolo viene salvato come l'hai scritto e
  preso appena compare.
- La qualità di un titolo si sceglie **solo dal profilo**: la finestra ha un
  unico campo *Profilo di qualità* e sotto un collegamento **Crea o modifica i
  profili** che apre la scheda *Libreria* delle impostazioni. Senza profilo il
  titolo accetta qualsiasi risoluzione. Sotto il campo una riga spiega il profilo
  scelto: un profilo è l'insieme delle qualità accettate, e tra le copie che
  passano i filtri viene presa la migliore.
- L'anteprima nella finestra, *Cosa verrebbe preso ora*, mostra cosa verrebbe preso: **una sola
  copia per film o per episodio**, la migliore (sciame sano, poi qualità, poi
  PROPER/REPACK, poi seed), come fa il download automatico. Sotto, chiusi, ci
  sono due gruppi con il loro conteggio: *Altre copie che passano i filtri*, con
  il motivo per cui valgono meno (qualità più bassa, meno seeder…), e *Scartate
  dai filtri*, con il filtro che le esclude.
- Se le release trovate non corrispondono al tipo scelto (un film cercato come
  serie, senza numeri di episodio, o il contrario) la finestra lo dice e offre
  **Passa a Film** o **Passa a Serie**. Per un titolo nuovo, categoria e cartella
  sono quelle dell'ultimo titolo salvato dello stesso tipo, finché non scrivi le
  tue.

![Episodi](screenshots/gx-core/it/wanted-episodes.png)

### Profili di qualità e aggiornamenti

In **Impostazioni → Libreria → Profili di qualità** si crea un profilo con le
risoluzioni accettate (360p…2160p) e una **soglia**; è l'unico modo per fissare
la qualità di un titolo. Con la soglia, un episodio già scaricato a 720p viene
sostituito da una release 1080p quando arriva: il nuovo torrent entra, il
vecchio esce dalla sessione e **i file restano**.

![Profili di qualità](screenshots/gx-core/it/quality-profiles.png)

### Elenco episodi reale (opzionale)

In **Impostazioni → Serie e film** si può attivare **TVmaze**: il titolo della
serie viene inviato a `api.tvmaze.com` e gx-core conosce gli episodi già andati
in onda, anche se nessuna release è mai passata dai feed. È spento per default;
senza corrispondenza la pagina continua con quello che hanno visto feed e
indexer e lo dice sulla riga.

## 5. RSS, archivio e ricerca

**RSS e indexer** gestisce i feed, gli indexer Torznab e l’archivio locale:
riempie l’archivio e risponde alle ricerche, ma non decide da solo cosa
scaricare. Un indexer si può provare con **Prova** già nella finestra in cui lo
si aggiunge o modifica, prima di salvarlo. I feed si possono raggruppare in
cartelle, provare prima del salvataggio e importare o esportare in un file. Le
regole ordinate PASS/FAIL, con anteprima live e azioni (cartella, categoria, tag,
pausa, sequenziale, primo/ultimo, top), si gestiscono nella sezione avanzata di
**Serie e film**: servono solo per ciò che nessun titolo copre.
**Archivio** rende ricercabile tutto ciò che i feed hanno restituito, anche
quando non è stato scaricato. **Cerca** interroga gli indexer in parallelo e
mostra dimensione, seed, peer, età e indexer; ogni risultato si aggiunge subito
o con le opzioni (destinazione, categoria, tag).

## 6. Statistiche e impostazioni

**Statistiche** mostra il grafico 1 h / 24 h / 7 g, i totali di sessione e di
sempre, disco e cache, rete, coda e torrent più attivi. **DHT e fonti di peer**
elenca i nodi DHT (buoni e noti, IPv4 e IPv6, per distanza da questo nodo), le
ricerche in corso, se nell'ultima ora altri nodi hanno raggiunto questo
dall'esterno (se no, la porta UDP è forse chiusa sul router), i client
rifiutati e lo stato della lista di tracker.

![Statistiche](screenshots/gx-core/it/stats.png)

**Impostazioni** è divisa in sette schede — **Cartelle e file**, **Rete**,
**Banda**, **Coda**, **Libreria**, **Interfaccia** e **Sistema** — così ogni
gruppo di opzioni si apre da solo invece di scorrere un unico elenco lungo:
cartelle e azioni a fine download, rete e protocolli, limiti di velocità e
scheduler per giorno, coda e cache, categorie e profili di qualità con DLNA,
lingua e notifiche, manutenzione e aggiornamento. La ricerca in alto cerca in
tutte le schede insieme; il pulsante **Salva** resta in fondo e salva comunque
tutta la pagina, anche i gruppi delle schede chiuse. Dopo un salvataggio o
un'azione dentro una scheda (aggiungere una categoria, salvare un profilo,
provare la porta, inviare una notifica di prova) la pagina resta su quella
scheda e conferma con un messaggio in basso a destra, così si vede che il
pulsante ha fatto qualcosa.

![Impostazioni](screenshots/gx-core/it/settings.png)

Alcune opzioni sono l'equivalente nativo di quelle di qBittorrent: **Ricontrolla
i dati al completamento del download** (Coda) verifica i file una volta prima di
seminarli; **Modalità anonima** (Rete) nasconde la versione del client ai peer e
ai tracker pubblici, senza nascondere l'indirizzo IP; **Annuncia a tutti i
tracker di un tier** (Rete, attivo di default) interroga insieme tutti i tracker
di un tier con più tracker; e **Interfaccia → Lingua** elenca ogni language pack
messo in `<data>/lang` accanto alle sei lingue integrate.

**Rete → Fonti di peer e client** raccoglie tre regole che funzionano dal primo
avvio, ognuna con un interruttore e un valore che puoi cambiare: **Rifiuta i
client della lista** respinge i client noti per prendere senza restituire (la
lista suggerita — prefissi del peer ID come `-XL` e nomi — è già lì);
**Aggiungi i tracker di una lista pubblica** aggiunge la lista «best» del
progetto *trackerslist*, scaricata ogni giorno, ai nuovi torrent pubblici, mai
ai privati; **Mostra il paese di ogni peer** scarica il database gratuito DB-IP
una volta al mese (o legge un tuo file CSV) e ogni ricerca resta sulla
macchina. **Banda → Quota di upload per i peer che restituiscono**
dà quella percentuale di un upload limitato prima ai peer che rimandano dati a
un torrent che stai ancora scaricando; il resto va al seed, e la quota che un
gruppo non usa passa all'altro.

La gestione delle categorie e il loro percorso è nella stessa pagina: è ciò che
fa funzionare davvero la gestione automatica dei torrent.

![Categorie](screenshots/gx-core/it/categories.png)

### Velocità automatica (misura la linea)

In **Impostazioni → Banda → Velocità automatica (misura la linea)** lasci che sia
gx-torrent a trovare la velocità invece di fissarla: sonda la latenza di andata
e ritorno verso Google e Cloudflare (o un host scelto) e muove **download e
upload insieme**, abbassandoli quando la linea si mette in coda e rialzandoli
quando la latenza scende. Un limite manuale resta il tetto, e i massimi reali
della linea, se li conosci, gli fanno raggiungere prima il punto giusto; con i
massimi a 0 li scopre da solo. **Ottimizza** nella stessa scheda azzera i due
limiti e accende la velocità automatica. È spenta per default.

### Notifiche

In **Impostazioni → Interfaccia → Notifiche** il client ti dice cosa succede
sugli stessi canali di Gextto e indexarr: **Telegram**, un **webhook** generico
(formato JSON, Discord, Slack, Gotify, ntfy o Pushover), **Discord**, **Slack**,
**Gotify**, **ntfy**, **Pushover**, un server **Apprise**, l’**e-mail** e uno
**script personale**. Compila quelli che usi e lascia vuoti gli altri: ogni
canale compilato riceve ogni evento attivo, e un servizio lento non trattiene
gli altri. Tre interruttori scelgono gli eventi — *Download completato*, *Feed
ha aggiunto torrent*, *Errore del feed* — e **Invia prova** prova in una volta
tutti i canali salvati. Lo script riceve l’evento nelle variabili
`GX_TORRENT_*` (app, evento, titolo e messaggio), mai sulla riga di comando.

## 7. Quanto costa in CPU e RAM

Motore, coda, pagina, RSS e API compatibile con qBittorrent sono un solo
processo Go: nessun motore esterno, nessuna libreria C, nessun server di
database. Questi numeri sono l’intero demone, misurati su un **mini-PC Intel N97**
(4 core, 16 GB di RAM), con DHT attiva e un filtro IP completo caricato
(172.740 regole); la riga a riposo è il campione del 6 novembre 2026, le altre
sono del 26–30 ottobre 2026:

| Situazione | CPU | Memoria (RSS) |
| --- | --- | --- |
| A riposo | **0,3–0,5 %** di un core | **28–30 MB** |
| In download da sciami pubblici a 8,2–8,8 MB/s con 116–132 peer | **18–37 %** di un core, **2,0–4,3 s di CPU per 100 MB** | — |
| Trasferimento in loopback (seed e leecher sullo stesso host) | **7,5–8,3 s di CPU per 1,09 GiB** per entrambi i lati | **≈ 100 MB di picco** |
| Cinque minuti dopo un picco, senza trasferimenti | — | **550 MB → 35–40 MB** |

A riposo il processore fa soprattutto lavoro di rete vero — DHT e handshake dei
peer in arrivo — non polling interno. Il tetto di connessioni è dimensionato
sulla macchina (55 peer per torrent e 300 in totale su questo host a 4 core), e
i buffer dei pezzi tornano dopo un picco invece di restare riservati. Macchina,
data e comando di ogni numero sono in [`measurements.md`](measurements.md).

## 8. Dal telefono

La pagina è responsive e installabile come app: manifest e service worker
mettono in cache solo le risorse condivise, mai pagine o risposte autenticate.
Quando c’è una password compare **Esci**.

Sul telefono ogni torrent è una scheda (nome, barra, stato e velocità) e
l’archivio è una scheda per voce, con titolo, dimensione, seed e i pulsanti
**Add**, **Copy magnet** ed eliminazione; la barra delle sezioni scorre di lato
e porta al centro la pagina in cui sei. Nel dettaglio i nomi dei file restano
leggibili e la tabella scorre di lato.

![Mobile](screenshots/gx-core/it/mobile.png)

## 9. Integrazioni

gx-core espone l’**API compatibile con qBittorrent** (`/api/v2`) per Sonarr,
Radarr, Lidarr, Readarr, Prowlarr e le app mobili. In **Impostazioni → Rete** si
impostano l’**API key** (`X-Api-Key` o Bearer) e la versione riportata da
`app/version` (default `4.6.7`). L’API nativa `/api/v1`, Prometheus e SSE
restano disponibili per script e automazioni. Un feed conserva il suo
identificativo quando lo rinomini, lo sposti o ne cambi l’indirizzo, le regole
riportano l’ultima corrispondenza e gli episodi già presi, e i tag impostati da
un client restano: le app che leggono questi dati li trovano pieni. La
compatibilità è ampia ma non è un clone al 100%: i limiti sono in
[`gx-core.md`](gx-core.md) §6.

## 10. Sicurezza

- La pagina ascolta su `0.0.0.0:8080` nel container; il login è opzionale ma
  consigliato se la esponi oltre la LAN.
- CSRF, DNS rebinding e “cosa conta come LAN” sono gestiti lato server; i proxy
  fidati vanno dichiarati.
- L’API key e il token sono segreti: non metterli in URL pubblici.
- I web seed e le sorgenti magnet non raggiungono la rete locale se non lo
  consenti esplicitamente.

## 11. Riprodurre l’ambiente di questo manuale

L’ambiente delle immagini è un container `gx-torrent` con quattro torrent
pubblici e legali, un paio di categorie e un titolo seguito. I passi sono quelli
del capitolo 1; i torrent si aggiungono da **Aggiungi** o dall’API:

```bash
curl -X POST --data-urlencode \
  'urls=https://webtorrent.io/torrents/big-buck-bunny.torrent' \
  http://127.0.0.1:8080/api/v2/torrents/add
```

Nessun dato personale, nessun tracker privato, nessun contenuto protetto.

## 12. Sostenere il progetto

gx-torrent è libero e non ha pubblicità. Se ti è utile, il pulsante **Dona** è
sempre in basso a destra nelle pagine dell’interfaccia: apre PayPal in una nuova
scheda e la donazione va allo sviluppo. Sul telefono resta il cuore, senza
scritta. Lo stesso collegamento è nel README.
