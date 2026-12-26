# minecraft-server

A self-hosted Minecraft Java server that runs on [Infrared](https://darkshift.io), from Darkshift. It is
one Go program. It fetches a pinned Java runtime and [Paper](https://papermc.io) onto the environment's
volume, runs the server, and serves a status page, an admin page and backups on the environment's HTTPS
address.

## What it does

- **Players join with the Minecraft Java client.** The environment's zone claims TCP port 25565 through the
  org's network service, and Infrared gives the port an address. A player types that address into the
  client. The network service is an add-on of the hosted plane: an org turns it on, and it is paid.
- **The server's status over UDP.** Minecraft's query protocol answers on UDP 25565 when the zone claims
  that port as UDP too.
- **Each player's own address.** With `proxyProtocol: true` on the zone's TCP port and `PROXY_PROTOCOL=true`
  here, the server sees the address each player connects from. Set both or neither: with one and not the
  other, nobody can connect.
- **An admin page** at `/admin`: the allow list, the operators, the guest mode, who has played, a one-line
  console, the backups and how to restore. A change
  there needs no restart, so nobody playing is dropped.
- **Backups.** Snapshots of the world on a schedule, kept on the volume, with download, upload and restore.
  Infrared's volume copies keep the whole volume off the cluster as well.
- **A control room** at `/`, and the same as JSON at `/status.json`: what the server is doing, the address
  to join, players online, ticks a second and tick time, CPU and memory, the world's size, uptime over 24
  hours, 7 and 30 days with a bar for each day, hours played, the newest snapshot and a link to the map. It
  names no player; the admin page lists who has played. It answers 503 while the game has failed for good,
  so the platform sees the server as down although the page is up. Uptime counts from the first minute the game
  ran, a minute as up only when the game is running, and a minute this process did not see as down. The numbers that outlive a restart
  are kept in `stats.json` on the volume. The page carries Darkshift's goat and a "Run your own world" link
  (`FUNNEL_URL`).
- **A 3D map in the browser** at `/map/`, when `WEB_MAP=true`. See [Web map](#web-map).
- **It starts the server again after a crash.** When the server exits by itself, it is started again after
  a few seconds: at most 5 starts in 10 minutes, each after a longer wait. Then the phase is `failed` and
  says that it gave up and why. The status page says how often the server was restarted and since when.
- **The game port over a websocket** at `/ws`: each binary frame carries the bytes a Minecraft client would
  send over TCP. `tools/mcping` asks a server for its status that way.
- **The runtime and the server are pinned.** Temurin's Java 25 runtime and Paper 26.3 are downloaded once,
  each checked against a SHA-256 in `runtime.go`, and kept on the volume. Nothing runs that does not match.
  The map's plugin is pinned the same way.
- **A clean stop.** On SIGTERM it tells Paper to stop, which saves the world, and waits up to 25 seconds.

## Install it as a stack

[worldkeep](https://github.com/save-the-world-org/worldkeep) installs this server into an Infrared org you
can already use, with your own Infrared credentials: its repository (a copy of this one at a tagged
release), its Product and zone, its variables and its admin token. Its manifest,
[`stacks/world/stack.yaml`](https://github.com/save-the-world-org/worldkeep/blob/main/stacks/world/stack.yaml),
lists every Product, zone, value and secret an install makes. Later, the same hub makes the world's showcase
site on demand (`SHOWCASE_SETUP_URL`).

This repository holds code alone. Everything that belongs to one world is an instance setting, kept in its
Product's zone and never here: its name (`WORLD_NAME`), its admin token (`ADMIN_TOKEN`, secret), where its
backups go (the zone's volume copies, and `BACKUP_EVERY` and `BACKUP_KEEP`), its addresses (the zone's
address and `GAME_ADDRESS`) and its players (the allow list on the admin page, or `ALLOW_PLAYERS` and
`OP_PLAYERS`).

## Run it on Infrared

1. Make a Product from this repo.
2. Give its environment a volume at `/data` and 3 GiB of memory.
3. Set the variable `EULA=true`. That accepts
   [Minecraft's End User License Agreement](https://aka.ms/MinecraftEULA), so read it first.
4. Set `ADMIN_TOKEN` and mark it secret. Use 16 characters or more that nobody can guess, for example the
   output of `openssl rand -hex 24`.
5. Turn on the network service for your org.
6. Claim two ports on the environment's zone (**Ports** in its settings, `ports:` on the zone): TCP 25565
   for the game, with **Send the client's address** (`proxyProtocol: true`) on to match
   `PROXY_PROTOCOL=true`, and UDP 25565 for the query protocol, which Bedrock players use instead when
   `BEDROCK=true`. They are two ports on the same number. Infrared gives them an address. See Infrared's
   [Ports for apps that are not websites](https://docs.infrared.darkshift.io/next/products/network-ports).
7. Open `/admin` on the environment's HTTPS address and sign in with the token.
8. Allow your friends by their Minecraft names. On a new world the allow list is on, so only the players
   you allow can join. The admin page warns you when it is off.
9. Give them the address of the port. They add it as a server in the Minecraft Java client. Where the
   install names an org's entry, as the hosted plane does, give them the name Infrared shows above the
   address, such as `net.<your org's label>.<the install's domain>`: it stays the same when the address
   changes, and 25565 is the port the client assumes.

A zone set up this way, as the [world stack](#install-it-as-a-stack) installs it, has these settings in its
Product's spec (`spec.delivery.zones[]`). The volume's `backup` asks Infrared to copy the volume off the cluster
every six hours, where the install has volume copies.

```yaml
- name: world-production
  environment: release
  resources:
    cpu: "1"
    memory: 3Gi
  storage:
    - name: data
      size: 20Gi
      mountPath: /data
      backup:
        schedule: "0 */6 * * *"
  ports:
    - name: minecraft
      port: 25565
      protocol: TCP
      proxyProtocol: true
    - name: query
      port: 25565
      protocol: UDP
  env:
    - {name: EULA, value: "true"}
    - {name: WORLD_NAME, value: "My world"}
    - {name: WEB_MAP, value: "true"}
    - {name: BACKUP_EVERY, value: 6h}
    - {name: BACKUP_KEEP, value: "4"}
    - {name: PROXY_PROTOCOL, value: "true"}
    - {name: BEDROCK, value: "true"}
  secretEnv:
    - name: ADMIN_TOKEN
```

Leave `ALLOW_PLAYERS` unset and keep the allow list on the admin page. A name allowed there stays allowed
across restarts, because Paper keeps the list on the volume.

## The admin page

The admin page is off until `ADMIN_TOKEN` is set to 16 characters or more. While it is off, every `/admin`
address answers 404 and the status page says how to turn it on.

Sign in at `/admin` with the token. A script sends the token as a header instead:

```sh
curl -H "Authorization: Bearer <token>" https://<address>/admin/players.json
```

After five wrong tokens in a row, from anyone, no token is taken for a minute.

- **Allowed players and operators.** Type a Minecraft name and press the button. The server looks the name
  up with Mojang, so a name nobody holds is refused. Its answer shows in the log lines on the page.
- **Welcome.** A player's name and a message of up to 60 characters: the next time they join, the message
  goes across their screen in a big title, fireworks go off around them, and everyone sees it in chat. Once.
- **Guests.** What a player who is not an operator may do: look but not touch (adventure), watch only
  (spectator), or off, which leaves the game's own mode. It is set when a player joins and at once for
  everyone online, and it is kept on the volume. A builder is a guest who may build anyway. The allow list
  has a switch here too.
- **Console.** Send one command to the server, such as `list` or `say hello`. `stop` is refused: the platform
  restarts the server, so restart the environment there.
- **Log.** The newest 200 lines of the server's log.
- **Backups.** See below.

The server takes commands only while its phase is `running`. Otherwise the answer is 409 and a sentence
that says why.

When `ALLOW_PLAYERS` is set, the allow list is brought back to that setting on every start. A change made on
the admin page then lasts only until the next start, and the page says so.

| Route | What it does |
|---|---|
| `GET /admin` | The page, or the sign-in form. |
| `POST /admin/login` | Sign in. Form field `token`. |
| `POST /admin/logout` | Sign out. |
| `GET /admin/players.json` | The allow list, the operators, the phase and the log lines. |
| `POST /admin/players/allow` | Allow a player. Form field `name`. |
| `POST /admin/players/remove` | Remove a player from the allow list. Form field `name`. |
| `POST /admin/players/op` | Make a player an operator. Form field `name`. |
| `POST /admin/players/deop` | Make a player no longer an operator. Form field `name`. |
| `POST /admin/allow-list` | Turn the allow list on or off. Form field `on`: `true` or `false`. |
| `POST /admin/guests` | Set the guest mode. Form field `mode`: `adventure`, `spectator` or `off`. |
| `POST /admin/players/builder` | Let a guest build while a guest mode is on. Form field `name`. |
| `POST /admin/players/unbuilder` | Make a builder a guest again. Form field `name`. |
| `POST /admin/command` | Send one console command. Form field `command`, at most 32,500 characters, as in Minecraft. |
| `GET /admin/backups.json` | The snapshots, the schedule, and how the last snapshot and restore went. |
| `POST /admin/backups/settings` | Set the schedule. Form fields `every` (a duration such as `6h`, or `off`) and `keep` (how many snapshots stay). |
| `POST /admin/backups/tidy` | Delete the uploads a newer snapshot already holds. |
| `POST /admin/backups/now` | Take a snapshot now. Optional form fields `name`, a name for it, and `pin=on`. |
| `GET /admin/backups/<name>` | Download a snapshot. |
| `POST /admin/backups/<name>/name` | Name a snapshot. Form field `name`; empty takes the name away. |
| `POST /admin/backups/<name>/pin` | Pin a snapshot, so the schedule never deletes it. |
| `POST /admin/backups/<name>/unpin` | Unpin a snapshot. |
| `POST /admin/backups` | Upload a snapshot in one request. The body is the `.tar.gz` file, at most 2 GiB, but Infrared's edge takes about 100 MB in one request: upload a larger one in parts. |
| `POST /admin/upload/<id>?offset=<n>` | Add one part of an upload in parts, up to 64 MB. `<id>` is 16 to 64 lower-case hexadecimal characters you choose; `offset` is 0 for the first part, then the size so far, which each answer gives as `size`. |
| `POST /admin/upload/<id>/done` | Keep an upload in parts as a snapshot, once every part is in. |
| `POST /admin/backups/<name>/delete` | Delete a snapshot. |
| `POST /admin/backups/<name>/restore` | Restore a snapshot. |

`<name>` is a snapshot's file name or the name you gave it, such as `Christmas%202026`.

A POST answers JSON when the request has `Accept: application/json`, and otherwise sends the browser back to
the page.

## Backups and restore

A snapshot is a `.tar.gz` of the server's folder: the world, the allow list, the operators, the ban lists,
`server.properties`, `config/` and `plugins/`. It leaves out what Paper downloads or writes again: `logs/`,
`cache/`, `libraries/` and `versions/`. It also leaves out `bluemap/`, the rendered web map: it is large and
is rendered again from the world. The map's settings are in `plugins/`, and are carried. Snapshots are kept in `backups/` on the volume and named by the time
they were taken, in UTC, such as `20261211T140500Z.tar.gz`.

**Snapshots live on the same volume as the world.** They protect against a bad edit or griefing. They do not
protect against losing the volume. Two ways keep a copy elsewhere:

- **Infrared's volume copies.** With `backup` on the zone's volume, as in [Run it on Infrared](#run-it-on-infrared),
  Infrared copies the whole volume, snapshots included, to storage outside the cluster on its schedule. See
  [Copies of a volume](https://docs.infrared.darkshift.io/next/products/volume-copies). Getting one back is not
  built in Infrared yet.
- **Download a snapshot**, to keep on a computer of your own:

```sh
curl -H "Authorization: Bearer <token>" -o world.tar.gz \
  https://<address>/admin/backups/20261211T140500Z.tar.gz
```

- **The schedule.** While the server runs, a snapshot is taken every `BACKUP_EVERY`, 6 hours unless you set
  it. `BACKUP_EVERY=off` turns the schedule off. A new server takes its first snapshot soon after it starts.
- **How many are kept.** After each snapshot the oldest are deleted, so that `BACKUP_KEEP` stay, 4 unless you
  set it. Pinned snapshots are not counted and never deleted.
- **Pin and name.** Press **Pin** beside a snapshot to keep it until you unpin it; it cannot be deleted while
  it is pinned. Give a snapshot a name, such as `Christmas 2026`, to find it again: a name belongs to one
  snapshot (compared without regard to case), is up to 60 characters without a slash, and can stand for the
  file name in every address above. **Back up now** takes a name and a pin too. A download of a named snapshot
  is saved as the name and the stamp, such as `christmas-2026-20261224T120000Z.tar.gz`. Names and pins are kept
  in `backup-settings.json` on the volume, beside the schedule. Each pinned snapshot stays in every one of
  Infrared's copies of the volume, so it costs storage until you unpin it.
- **Free space.** A snapshot is skipped when the volume has less free space than twice the newest snapshot's
  size, or less than 200 MB when there is no snapshot yet. The status page and the admin page say so.
- **While the server runs.** The server is told to write the whole world to disk and to pause saving. The
  snapshot is taken, and saving is turned on again. Players keep playing.
- **Restore.** Press **Restore** beside a snapshot. The server stops, which drops everyone playing. A snapshot
  of the current state is taken first and named with `-before-restore`. Then the snapshot you chose replaces
  the server's folder and the server starts again. The status page shows the phase `restoring` meanwhile. If
  the snapshot cannot be put in place, the earlier contents are put back and the server starts on them.
- **Upload.** A snapshot you downloaded can be uploaded again, here or to another server. It is kept only if
  it reads as a snapshot. One with links, devices or paths outside the server's folder is refused. The admin
  page sends a file in parts of 32 MB, so a snapshot up to 2 GiB gets past the edge's limit on one request;
  a script does the same with `/admin/upload/<id>`.

To restore on an empty volume: start the server on the new volume, upload a snapshot, and restore it.

```sh
curl -H "Authorization: Bearer <token>" -H "Accept: application/json" \
  --data-binary @world.tar.gz https://<address>/admin/backups
curl -H "Authorization: Bearer <token>" -H "Accept: application/json" \
  -X POST https://<address>/admin/backups/<name the upload answered>/restore
```

## Web map

`WEB_MAP=true` adds a map of the world that anyone with the address can look at and fly around in, in a
browser: `/map/` on the environment's HTTPS address. It is rendered by the plugin
[BlueMap](https://bluemap.bluecolored.de) 5.31, which the server downloads from Modrinth, checks against a
SHA-256 in `webmap.go` and puts in `plugins/`. The status page links to the map, and `/status.json` has
`"map": true`. Without `WEB_MAP=true` the plugin is removed on the next start and `/map/` answers 404.

- **It downloads Minecraft's client file from Mojang.** BlueMap needs the game's textures and models, and
  fetches the Minecraft client (about 40 MB) from Mojang's servers the first time. Setting `WEB_MAP=true`
  accepts that download under [Minecraft's End User License Agreement](https://aka.ms/MinecraftEULA), as
  `EULA=true` does for the server: the file is Mojang's, stays on the volume and is not to be passed on.
- **The overworld only**, as one map called World. There is no map of the Nether or the End.
- **Render a town, not the whole world.** `WEB_MAP_RADIUS=256` renders only the square that reaches 256
  blocks from `WEB_MAP_X`, `WEB_MAP_Z` in each direction. Unset or `0`, everything that exists is rendered.
- **It is public and read-only.** `/map/` needs no token, like the status page, and takes only GET and HEAD.
  BlueMap's own web server listens on `127.0.0.1:8100` alone, and the server passes `/map/` on to it.
  Players are not shown on the map.
- **It keeps itself up to date.** BlueMap renders what changed, a little after the world is saved. To render
  now, send `bluemap update world` from the admin page's console; `bluemap` alone says how far it is.
- **The settings are written on every start**, at the end of BlueMap's files in `plugins/BlueMap/`, after a
  line that says so: `core.conf`, `webserver.conf`, `plugin.conf` and `maps/world.conf`. What stands above
  that line is kept. Every `plugins/bluemap-*.jar` is the server's to put there and to remove.
- **Drawing a large world sooner.** One thread draws the map, so the game always comes first. To draw a large
  world the first time, give the environment more CPU for a few hours and set `WEB_MAP_THREADS` to one less
  than its CPUs; then set both back. What is drawn is kept on the volume, so a restart carries on.
- **Snapshots leave the rendered map out.** A restore deletes what BlueMap drew (`bluemap/web/maps`), and the
  map of the restored world is drawn from nothing. BlueMap redraws a region only when the world's file is newer
  than its drawing, and a restored world's files keep the times they were packed with, so the old drawing would
  otherwise stay.
- **How far it is.** While the map is on and the game runs, the server asks BlueMap every 30 seconds, and the
  admin page shows the answer: a bar while it draws, the time BlueMap says is left, the threads and the region
  (a 512-block square) it is on. `/admin/players.json` has it as `map`.

**Pins.** Points on the map a viewer can click, in sets they can turn on and off, such as a world's signs or the
places its players built. Send them to the admin API as a JSON list of sets:

```sh
curl -H "Authorization: Bearer <token>" -H "Accept: application/json" --data-binary @pins.json \
  https://<address>/admin/map/pins
```

```json
[{"id": "places", "label": "Places", "far": 100000,
  "pins": [{"label": "The castle", "detail": "Built in 2024", "x": 100, "y": 80, "z": -200}]}]
```

`id` is lower case letters, digits and dashes; `hidden` starts a set turned off; `far` is how far away, in blocks,
its pins are still shown. Up to 10 sets and 5,000 pins in all. They are kept in
`plugins/BlueMap/minecraft-server-pins.json`, so a snapshot carries them with its world, and show after the next
start or the console command `bluemap reload light`.

**What it costs.** Measured on an Apple Silicon Mac on 2026-12-15, with the 2,150 MB heap a 3 GiB
environment gets, one render thread, `WEB_MAP_RADIUS=256` and a town of 431,572 blocks built at the centre:

| | |
|---|---|
| Rendering the whole square from nothing (`bluemap force-update world`) | 54 seconds |
| CPU of the Java process while rendering | about 1.9 cores: the render thread, and the game, the collector and the compiler beside it |
| CPU of the Java process when nothing changes | 2 to 4 percent of a core; 2 to 3 with the map off |
| Heap in use after a collection | 314 MB on a new world with the map loaded, 474 to 522 MB after the town was built and rendered |
| The rendered map on the volume | 11 MB in 184 files |
| Everything else BlueMap keeps on the volume | 46 MB, of which Minecraft's client file is 40 MB |

Rendering is CPU work, about 100 core-seconds for this square, and it shares the environment's CPU with
the game. With a quarter of a CPU that is seven minutes or more of rendering, during which the game gets
less. Give an environment that has the map on 1 CPU or more, 2 while something large is being built, and
keep the 3 GiB of memory. While nobody builds, the map costs nothing to speak of.

## Bedrock players

`BEDROCK=true` lets players on Bedrock Edition (phones, tablets, Windows, and consoles through a workaround)
join this Java server, through the plugins [Geyser](https://geysermc.org) 2.12.2 and Floodgate 2.2.5. Both
are downloaded from GeyserMC, checked against a SHA-256 in `bedrock.go` and put in `plugins/`; without
`BEDROCK=true` they are removed on the next start.

- **They join on UDP 25565**, the port the zone already claims for the query protocol, over RakNet. The
  query protocol is turned off while Bedrock is on, as both cannot listen there. A Bedrock player adds a
  server with the game address and port 25565.
- **No Java account is needed.** Floodgate lets a Bedrock player in with their Xbox account. Their name
  shows with a dot before it, such as `.Steve`. With the allow list on, allow one on the admin page: type
  their gamertag and choose Bedrock (it sends `fwhitelist add <gamertag>`, spaces as underscores). The
  player has to try joining once first, as Floodgate only allows a gamertag it has seen. The guest mode
  applies to them too.
- **NetherNet, Bedrock's newer transport, is not reachable yet.** Geyser listens for it on port 19133, TCP
  and UDP, with its own signaling, inside the pod only: nothing registers the server with an outside
  service. A zone that claims 19133 as TCP and UDP would open it.
- **Geyser is configured through its environment variables** (`GEYSER_` and the setting's path), which it
  reads over its own file, so the file in `plugins/Geyser-Spigot/` is never edited.
- **Consoles have no box for a server address.** A PlayStation, Xbox or Switch reaches a server like this
  only through a DNS workaround such as BedrockConnect.

## Showcase site

The admin page's **Showcase site** section builds a website about the world, to share with friends and to
keep for good, even once the server is gone: the map, every territory with its story and pictures, the
whole flight through the world at any speed, and a highlight reel. It is asked for here and built the way
the map is drawn, as a job whose progress the page shows, but by a worker outside this process: the
showcase factory, [save-the-world-org/world-showcase](https://github.com/save-the-world-org/world-showcase).
The factory runs where the world's film and ffmpeg are (the film is recorded with the Minecraft client, and
encoding it would take the CPU the game needs here), and later wherever a cloud worker runs it.

Press **Build the site** to queue a build, and **Publish** to put the newest finished build live. Jobs are kept
in `showcase.json` on the volume, the newest 20. The worker signs in with `Authorization: Bearer <token>`:

| Route | Who | What |
|---|---|---|
| `GET /admin/showcase.json` | page, worker | The jobs, newest first, with `current` (the job in hand), `published` (the newest site's address) and `worker.seen` |
| `POST /admin/showcase/build` | person | Queue a build. 409 while one is waiting or running |
| `POST /admin/showcase/publish` | person | Queue a publish. 409 while one waits or runs, or before any build has finished |
| `POST /admin/showcase/next` | worker | Claim the oldest queued job: 200 with the job, now `running`, or 204 when there is none |
| `POST /admin/showcase/status` | worker | `{"job", "state": "running" \| "done" \| "failed", "step", "detail", "percent", "steps", "result": {"url", "pr"}}`, up to 64 KiB. A status for no known job is recorded as a build run by hand |
| `GET /admin/showcase/map.tar` | worker | BlueMap's drawn map as a tar (entries under `web/`), streamed: the site keeps it as its static 3D map |
| `GET /admin/showcase/pins.json` | worker | The map's pins as stored: the named places and signs |

A job running with no word from the worker for two hours is marked failed. The page says whether a worker
has been here in the last ten minutes.

## What does not exist yet

- **Infrared's volume copies cannot be downloaded or restored yet.** Download a snapshot here to keep one you
  can put back.
- **No play in the browser.**
- **The map cannot be asked to render again from the admin page's buttons.** The console there takes
  BlueMap's own commands, such as `bluemap update world`.
- **It is tested with a headless client, and not yet with the official Minecraft client.**

## Roadmap

- **Scenarios:** spend AI tokens to create scenarios in your world: builds, quests and events, from the admin.
  They will sit in the admin beside the showcase site, as jobs of their own.

## Run it here

```sh
make run     # the world goes under ./data
make ping    # asks the server for its status through the websocket
make verify  # vet and tests
```

`make run` accepts Minecraft's EULA for you, so read it first. To try the admin page, set `ADMIN_TOKEN`
before `make run`. The sign-in cookie is marked Secure, and a browser that does not treat `localhost` as
secure will not keep it. The bearer header works everywhere.

## Variables

| Variable | Default | What it is |
|---|---|---|
| `EULA` | none | `true` accepts [Minecraft's End User License Agreement](https://aka.ms/MinecraftEULA). The server does not start without it. |
| `ADMIN_TOKEN` | none | The secret that opens the admin page, 16 characters or more. Not set, or shorter, the admin page is off. Mark it secret. |
| `BACKUP_EVERY` | `6h` | How often a snapshot is taken while the server runs, as a duration such as `30m` or `12h`. `0` or `off` turns the schedule off. |
| `BACKUP_KEEP` | `4` | How many snapshots are kept. The oldest beyond that are deleted after each new one. |
| `DATA_DIR` | `/data` | Where the runtime, the server, the world and the snapshots are kept. |
| `PORT` | `8080` | The status page, the admin page, the map and the websocket. |
| `WEB_MAP` | `false` | `true` turns on the 3D map at `/map/`. It accepts BlueMap's download of Minecraft's client file from Mojang, under Minecraft's EULA. See [Web map](#web-map). |
| `WEB_MAP_RADIUS` | `0` | How many blocks from the centre the map renders, in each direction. `0` is no limit. |
| `WEB_MAP_X`, `WEB_MAP_Z` | `0`, `0` | The centre of the rendered square, and where the map opens. |
| `WEB_MAP_IGNORE_MISSING_LIGHT` | `false` | `true` draws chunks that have no light data as if in full daylight. A world converted from Bedrock (by Chunker) has none until the game loads each chunk, and BlueMap leaves such chunks black. Redraw after changing it: `bluemap force-update world`. |
| `WEB_MAP_AMBIENT_LIGHT` | `0` | The light every block gets in the browser, `0` to `1`. A world converted from Bedrock (by Chunker) can carry light data that says dark, and shows black at `0`; `1` shows it all in full light. It changes how the map is shown, not what is drawn: no redraw. |
| `WEB_MAP_THREADS` | `1` | How many threads draw the map at once, 1 to 8. Give the environment a CPU for each, plus one for the game, and set it back to 1 once a large world is drawn. |
| `ALLOW_PLAYERS` | not set | Minecraft names, separated by commas: the server's allow list is brought to exactly these on every start. Not set, the allow list is left as it is, which is what the admin page needs. Set and empty, nobody is allowed. |
| `OP_PLAYERS` | none | Minecraft names made operators on every start. Nobody is removed. |
| `PROXY_PROTOCOL` | `false` | `true` makes the game port read the PROXY protocol, so the server sees each player's own address behind Infrared's network service. Set it together with `proxyProtocol: true` on the zone's TCP port: with one and not the other, nobody can connect. |
| `BEDROCK` | `false` | `true` lets Bedrock players join, through Geyser and Floodgate, on UDP 25565, and turns the query protocol off. See [Bedrock players](#bedrock-players). |
| `GAME_ADDRESS` | none | The address players type into the game, such as the zone port's address. The control room shows it with a copy button. Not set, it says to ask for it. |
| `FUNNEL_URL` | Darkshift's booking page | Where the control room's "Run your own world" leads, an `https://` address. `off` takes the link away. |
| `WORLD_NAME` | none | The world's name, up to 59 characters: the server's message of the day on every start, which the game's server list and the control room show. Not set, the message of the day stays as it is. |
| `SHOWCASE_SETUP_URL` | none | An `https://` address where a world with no showcase site gets one: the admin's Showcase section links to it until a site is published. The stack hub sets it to the install's page. |
| `MEMORY_LIMIT` | none | The container's memory limit in bytes. The Java heap is 70 percent of it, or 1024 MB when it is not set. |

## Not affiliated

Minecraft is a trademark of Mojang Synergies AB. This project is not affiliated with or endorsed by Mojang
or Microsoft, and ships none of their software: the server is downloaded from Paper when it first starts.
