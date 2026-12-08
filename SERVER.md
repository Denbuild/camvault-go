# Camera recorder and HTTP API

One Linux process records one static RTSP camera. `RTSP_URL` and `HTTP_PASSWORD` are required; the HTTP user is `camera`. `DATA_DIR` must be an existing absolute directory outside the checkout, writable only by the service account. `LISTEN_ADDR` defaults to `127.0.0.1:8080`. Runtime requires FFmpeg with RTSP and HLS support. Use an H.264 camera stream for broad player compatibility: video is copied without re-encoding and audio is omitted.

## Start locally

Verify the real volume **before creating the data directory**. Example for the volume on this host (use your own mount and UUID elsewhere):

```bash
mount=/mnt/camera-storage
mountpoint -q "$mount" && [ "$(findmnt -no UUID -T "$mount")" = "${STORAGE_UUID:?set UUID of the archive volume}" ] || exit 1
export DATA_DIR="$mount/camvault-data"
install -d -m 700 "$DATA_DIR"
df -h "$DATA_DIR"; df -i "$DATA_DIR"
read -rsp 'Camera RTSP URL: ' RTSP_URL; printf '\n'
read -rsp 'HTTP password: ' HTTP_PASSWORD; printf '\n'
export RTSP_URL HTTP_PASSWORD
go run .
```

Keep the listener on loopback. For remote viewing, use an SSH tunnel or an authenticated TLS reverse proxy, not Basic auth over a public plaintext connection. Give the service a dedicated OS account: FFmpeg's input URL is visible in its process arguments to local users with sufficient privileges. Don't put credentials in the repository or paste camera diagnostics into public logs. For a service, put secrets in a restricted environment file outside the checkout, require the storage mount and verify its identity at startup. One process may own a data directory at a time.

## Read-only endpoints

All paths require HTTP Basic authentication, including playlists and segment downloads. Only GET and HEAD are accepted. `curl -u camera http://127.0.0.1:8080/archive/` prompts for the password. Configure an HLS player to send the same credentials for the playlist **and** media requests.

| Path | Result |
|---|---|
| `/live.m3u8` | Rolling HLS playlist; 404 until first segment closes. |
| `/archive/` | JSON array of recording session names (UTC start plus random suffix). |
| `/archive/<session>/` | JSON array of finalized segment names; sort by numeric filename for playback order within the session. |
| `/archive/<session>/<number>.ts` | MPEG-TS segment; byte-range requests supported. |
| `/events/<session>/<number>.json` | Analytics report for the matching segment, or 404 until processed. |

FFmpeg publishes the segment by renaming `.ts.tmp` to `.ts` on the same filesystem, then atomically replaces the live playlist. Only the six latest segments are listed there. The target segment length is four seconds, but boundaries depend on camera keyframes. An EOF or failure triggers a retry after three seconds; socket I/O has a 15-second timeout. The last playlist may remain available during an outage and does not prove the camera is online. Each reconnect writes a new session without overwriting earlier footage.

The cold tier converts analyzed segments older than one hour to smaller H.264 MP4 files (default 720p maximum, 8 fps, 180 kb/s target). Archive listings and downloads include MP4. Reports survive the conversion. The raw video is kept if compression or validation fails. Configure with `CAMVAULT_COLD_HEIGHT`, `CAMVAULT_COLD_FPS`, and `CAMVAULT_COLD_KBPS`.

Retention runs at startup and hourly. Segments older than 183 days by filesystem modification time are removed along with matching analytics sidecars. This is an age policy, not a capacity guarantee: monitor free bytes and inodes, account for the actual stream bitrate, and do not expect earlier automatic eviction when the disk fills.

## Verify without a camera

`go test ./...` covers authentication, allowed paths, retention and retries. The optional fixture generates a small H.264 clip, uses the production HLS muxer, probes the playable segments, and checks that files which rolled out of the playlist remain archived. It never contacts a camera. On this host, after verifying the volume as above:

```bash
hermes-heavy -- /usr/bin/env CAMVAULT_FIXTURE=1 /usr/bin/bash -c 'cd "$1" && go test -count=1 -timeout 60s ./...' _ "$PWD"
```
