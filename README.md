# Aurora

Store your video files on Google Photos, chunked for HLS, and stream them from Google's servers, with unlimited storage.

Aurora mirrors video to Google Photos and hands you back an HLS link.

Give an HLS playlist, a video file, or a link to a video. It repackages the video into chunks, uploads the chunks to a Google Photos account, shares them in an album, and writes out an HLS playlist that plays the video straight from Google's servers using byte ranges. The playlist is served by Aurora itself.

It is a single Go binary with a small HTTP API, a built-in one-time Google sign-in page, and a background session renewer.

## What you need

| Requirement | Notes |
| --- | --- |
| A Google account | Everything is uploaded into its Google Photos. A dedicated account is recommended. |
| Google Chrome or Chromium | Used for the one-time sign-in and to keep the Photos web session alive. |
| Xvfb (Linux servers without a desktop) | Aurora starts it by itself when there is no display. Or set `renew.headless` to `true`. |
| ffmpeg and ffprobe | Only needed for "upload a file" and "upload by link". Mirroring an HLS playlist does not use them. |
| A proxy for the Google links (if you need the segments to be playable in browser) | See [The wrap worker](#the-wrap-worker). |
| Go 1.25 or newer | Only to build the binary. |

`gotohp-cli`, the uploader Aurora drives, does not need to be installed. Aurora downloads the pinned release on first start and checks its SHA-256 before using it.

## Build

```
go build -o aurora .
```

Cross-compile for a Linux server from any machine:

```
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -buildvcs=false -o aurora-linux .
```

## Configure

Copy `config.example.jsonc` to `/etc/aurora/config.jsonc` (or anywhere, and pass `-config`). The file is JSON with comments, so `//` and `/* */` comments are allowed.

The smallest working config is:

```jsonc
{
  "password": "pick-something-long",
  "base_dir": "/var/lib/aurora"
}
```

Everything else has a default. The most useful settings:

| Setting | Default | What it does |
| --- | --- | --- |
| `password` | none, required | The password people type when they upload. Can also come from the `AURORA_PASSWORD` environment variable. |
| `listen` | `127.0.0.1:10260` | Address the API listens on. Keep it on loopback and put a reverse proxy in front. |
| `base_dir` | `/opt/aurora` | Where jobs, output, session data and the downloaded `gotohp-cli` live. |
| `limits.min_free_gb` | `20` | New jobs are refused when free disk is below this, and file uploads and link downloads are stopped mid-transfer if it drops below. |
| `limits.max_active_jobs` | `2` | How many jobs run at once. The rest wait in the queue. |
| `transfer.wrap_base` | a placeholder | URL prefix of your wrap worker. See below. |
| `transfer.chunk_mb` | `32` | Size of the pieces uploaded to Google Photos. |
| `transfer.upload_procs` / `upload_batch` / `gotohp_threads` | `2` / `8` / `8` | Upload parallelism. Raise carefully, Google throttles at high counts. |
| `renew.interval_min` | `30` | How often the Photos session is refreshed. |
| `renew.no_sandbox` | on for root | Needed when Chrome runs inside a container or as root. |
| `gotohp.use_quota` / `gotohp.saver` | `false` / `false` | Passed to `gotohp-cli` as `--use-quota` and `--saver` only when `true`. Leave both off for the default upload mode. Just dont turn these on, these being off is the whole gimmick. |

Every other value (timeouts, retries, worker counts, progress weights) is in `config.example.jsonc`.

The config path is chosen in this order: the `-config` flag, the `AURORA_CONFIG` environment variable, `/etc/aurora/config.jsonc`, then `/etc/aurora/config.json`.

## Run

```
aurora serve -config /etc/aurora/config.jsonc
```

`aurora serve` is the default command. It starts the API and the background renewer. There is also a one-shot refresh:

```
aurora renew -config /etc/aurora/config.jsonc
```

### systemd

```ini
[Unit]
Description=Aurora
After=network-online.target
Wants=network-online.target

[Service]
User=aurora
Group=aurora
Environment=HOME=/var/lib/aurora
ExecStart=/usr/local/bin/aurora serve -config /etc/aurora/config.jsonc
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

Create the user first: `useradd --system --home-dir /var/lib/aurora --create-home --shell /usr/sbin/nologin aurora`.

## One-time Google sign-in

Do this once per server.

1. Start Aurora. The log says `no uploader account yet: open http://<listen>/login`.
2. Open `/login` in your browser. If the server is remote and Aurora listens on loopback, tunnel to it first:
   `ssh -L 10260:127.0.0.1:10260 user@server`, then open `http://127.0.0.1:10260/login`.
3. Enter the service password. The page shows a live view of a browser running on the server. Your mouse, keyboard and paste are forwarded to it.
4. **Step 1 of 2:** sign in to Google. This links the uploader account.
5. **Step 2 of 2:** sign in again. This connects Google Photos on the web, which is what the renewer uses.
6. The page says "All set". From now on Aurora refreshes the session by itself every `renew.interval_min` minutes and you never see this page again, unless Google logs the session out.

If Google asks for a phone prompt or another check, complete it in the same window.

`GET /api/status` tells you where things stand. `needs_login: true` means you still need to do the sign-in. `session_ok: true` means the stored session is fresh.

The login page controls a real browser on your server. Keep it behind the password, and put TLS in front of it if the server is reachable from the internet. 

## Mirror something

All write endpoints need the password in an `X-Upload-Password` header. Each one returns a job id right away, and the work continues in the background. If you close your client the job keeps running.

### Mirror an HLS playlist

```
curl -X POST http://127.0.0.1:10260/api/mirror \
  -H "X-Upload-Password: $PASSWORD" \
  -H "Content-Type: application/json" \
  -d '{"url":"https://example.com/video/master.m3u8"}'
```

Response: `{"job":"0123456789abcdef"}`

If the source needs a Referer or Origin, add them:

```
-d '{"url":"https://example.com/master.m3u8","referer":"https://example.com/","origin":"https://example.com"}'
```

Those headers are sent to the source only. Both must be full `http(s)` URLs.

What happens to the source:
- Every rendition and audio track in the master playlist is mirrored.
- AES-128 encrypted sources are decrypted segment by segment and uploaded unencrypted. The output playlists have no key line.
- Sources with one big file and byte ranges, or with many small separate segment files, both work. Small segments are merged into chunks of about `chunk_mb`.

### Upload a video file

Send the raw file as the request body. The file name goes in the query string.

```
curl -X POST "http://127.0.0.1:10260/api/upload?name=movie.mkv" \
  -H "X-Upload-Password: $PASSWORD" \
  --data-binary @movie.mkv
```

There is no size limit. Aurora checks the free disk space while the file arrives and refuses it, or stops, if it would drop below `min_free_gb`. The connection must stay open until the upload finishes, so the client has to stay running.

The file is repackaged to fragmented-MP4 HLS with `ffmpeg` stream copy. It uses the first video and the first audio stream, drops subtitles and data streams, and never re-encodes. If the codecs cannot be copied into HLS the job fails with an error instead of using CPU for a transcode.

### Upload a video by link

```
curl -X POST http://127.0.0.1:10260/api/link \
  -H "X-Upload-Password: $PASSWORD" \
  -H "Content-Type: application/json" \
  -d '{"url":"https://example.com/movie.mp4"}'
```

Aurora downloads the file, repackages it like an upload, and mirrors it. `referer` and `origin` work here too. Because the work happens on the server, the client can disconnect and come back to the job later.

### Follow a job

```
curl http://127.0.0.1:10260/api/job/0123456789abcdef
```

```json
{
  "id": "0123456789abcdef",
  "kind": "mirror",
  "name": "example.com",
  "status": "running",
  "stage": "transfer",
  "stage_label": "Uploading",
  "percent": 42,
  "bytes_done": 0,
  "bytes_total": 0,
  "log": ["12:01:07 prepared video_000.png 33.6MB in 4s"],
  "master_url": null,
  "error": null
}
```

`status` is `queued`, `running`, `done` or `failed`. When it is `done`, `master_url` is a path like `/m/0123456789abcdef/master.m3u8`. Put your host in front of it and give it to any HLS player. When it is `failed`, `error` says why. A job link is stable, so you can save it and check back later.

A job that is still running when Aurora restarts is marked failed with "interrupted by a server restart, please submit again".

## Other endpoints

| Method and path | Purpose |
| --- | --- |
| `GET /api/status` | Public health: `needs_login`, `session_ok`, `accepting`, `free_gb`, `min_free_gb`, `detail`. |
| `POST /api/auth` | Checks the password. Returns `{"ok":true}` or `401`. A wrong password is delayed by one second. |
| `GET /api/job/{id}` | Job state, described above. |
| `GET /m/{id}/...` | The finished playlists. |
| `GET /login` | The one-time sign-in page. |
| `POST /api/login/start`, `GET /api/login/stream`, `POST /api/login/input`, `POST /api/login/stop` | Used by the sign-in page. |

Status codes worth knowing: `401` wrong password, `507` the server is low on disk and not accepting uploads, `409` a sign-in session is already open.

## The wrap worker

The playlists Aurora writes point at Google's image servers, and those do not have cors set, so cant play on browser. Each segment URL is `transfer.wrap_base` followed by the URL-safe base64 (no padding) of the real Google URL. You need a small proxy at that prefix that decodes the path, fetches the Google URL with the `Range` header from the player, and returns the bytes with permissive CORS. A Cloudflare Worker is the usual choice.

Aurora does not include that worker. Without it the mirrors upload fine but will not play in browser. You can modify the source to not have wrapping if you dont need this.

## Behaviour to know about

- Each uploaded piece is a small PNG followed by the video bytes. The playlists use `#EXT-X-BYTERANGE` to skip the PNG, so HLS players play normally. Downloading a Google URL directly in a browser gives the PNG plus the data, not a clean file.
- Google Photos rejects single uploads above roughly 200 MB, so the video is always split into `chunk_mb` pieces.
- Temporary files are deleted when a job finishes or fails. Output playlists stay in `base_dir/out`.

## Troubleshooting

| Symptom | Likely cause and fix |
| --- | --- |
| `needs_login: true` | Do the [one-time sign-in](#one-time-google-sign-in). It also shows up if Google logged the session out. |
| `session is stale` | The renewer is failing. Read the `detail` text in `/api/status`, it includes the last renew error. |
| `bind: address already in use` on start | Something else uses the port, or on boxes with a wide ephemeral port range an outgoing connection is holding it. Change `listen`. |
| `no display available` | Install Xvfb, or set `renew.headless` to `true`. |
| `no chrome or chromium found` | Install Chrome, or set `renew.chrome_path`. |
| `gotohp-cli not found` | The auto download failed. Check outbound access to GitHub, or set `paths.gotohp_cli` to your own copy. |
| Uploads rejected with 507 | Free disk is under `limits.min_free_gb`. |
| The sign-in view freezes behind nginx | Turn proxy buffering off for `/api/login/stream`. |

Logs go to stdout, so `journalctl -u aurora` under systemd.

## nginx

```nginx
location /api/login/stream {
    proxy_pass http://127.0.0.1:10260;
    proxy_buffering off;
    proxy_read_timeout 1h;
}

location / {
    proxy_pass http://127.0.0.1:10260;
    client_max_body_size 0;
    proxy_request_buffering off;
}
```

`client_max_body_size 0` and `proxy_request_buffering off` matter for large file uploads. Add CORS headers here if a web page on another origin calls the API.

## Source layout

| File | Role |
| --- | --- |
| `main.go` | Commands, routes, startup. |
| `config.go` | Config structure, defaults, JSONC loading, validation. |
| `server.go` | HTTP handlers, password check, disk guard, job runners. |
| `jobs.go` | Job state, progress weights, persistence. |
| `mirror.go`, `hls.go` | Playlist parsing, chunking, decrypting, uploading, album and playlist output. |
| `photos.go`, `cookies.go` | Google Photos web calls and cookie reading. |
| `remux.go` | ffmpeg stream copy into HLS. |
| `gotohp.go` | Downloads and verifies `gotohp-cli`. |
| `renew.go`, `login.go`, `login.html` | Session renewer and the one-time sign-in page. |
