# Segment analytics (Linux)

The recorder must write to a temporary name such as `clip.ts.part`, then rename to `clip.ts` only after closing the complete segment. The scanner treats **every regular `*.ts` beneath `dataDir` as final**. Keep the tree trusted. `analyticsLoop(ctx, dataDir)` scans immediately, then every 30 minutes, processing pending segments in batches of up to 32; it does not follow directory symlinks. No database or message queue is needed. The worker runs locally; video is never sent to the model provider.

## Install

Install `ffmpeg`, `python3-opencv` and `python3-numpy` (Debian/Ubuntu packages). The service must be able to launch `hermes-heavy` from its PATH, and the heavy-job user must be able to read the model and recordings. The Python worker is embedded in the Go binary. There is intentionally no fallback that bypasses the resource guard. Set `CAMVAULT_MODEL_DIR` in the service environment to an absolute directory (default `/var/lib/camvault/models`).

To install the pretrained MobileNet-SSD VOC detector into an empty model directory on the intended mounted disk:

```sh
set -eu
: "${CAMVAULT_MODEL_DIR:?set an absolute path on the intended mount}"
mkdir -p "$CAMVAULT_MODEL_DIR"; cd "$CAMVAULT_MODEL_DIR"
base=https://raw.githubusercontent.com/chuanqi305/MobileNet-SSD/bb17b6c3eef36d80be441ae8e5339be66e8e3b7a
curl -fLSs "$base/deploy.prototxt" -o deploy.prototxt
curl -fLSs "$base/mobilenet_iter_73000.caffemodel" -o mobilenet_iter_73000.caffemodel
printf '%s\n' '2d180f723b3109e21f8287f6b3c691390d07b60eed998327cd3259ffa0e50608  deploy.prototxt' '52eed8be80522c152a17fb56740de705b79881bde1a167e0e747310523685fc7  mobilenet_iter_73000.caffemodel' | sha256sum -c -
```

Reports also include `duration_seconds` and UTC `started_at`: playlist program date/time when available, otherwise an approximation from file modification time minus media duration. See [timeline queries](TIMELINE.md) for per-object appearance and duration.

## Read events

Read `camera/day/clip.json` **next to** `camera/day/clip.ts` (replace the extension). This file interface is the event access mechanism. Example: `jq '.events[] | select(.label == "car")' camera/day/clip.json`. For recorder segments at `archive/<session>/<segment>.ts`, the authenticated read-only HTTP route `GET /events/<session>/<segment>.json` serves the same sidecar (use the basename without `.ts`). Missing JSON means pending, failed, or in progress—not a negative detection. An empty `events` array with positive `samples` means no sampled object met the threshold.

| Field | Meaning |
| --- | --- |
| `version` | Sidecar schema version, currently `1` |
| `segment`, `size_bytes`, `mtime_ns` | Source basename, byte length, Unix modification time in nanoseconds (use an integer-preserving reader to compare exactly) |
| `samples` | Number of frames analyzed at one frame per second |
| `events[].sample` | Zero-based sample index; nominal seconds since the first video frame, **not** wall-clock time |
| `events[].label`, `confidence` | `person` or `car`, raw detector score ≥ 0.5 |
| `events[].box` | `[left, top, right, bottom]`, each normalized to `[0,1]` from the upper-left corner |

Each event is one detected box in one sample, not a unique track or person count. Short appearances can be missed; scores are not calibrated probabilities. Decode/inference failures are logged and retried on subsequent scans. A Linux advisory lock on the source inode prevents cooperating scanners from running inference on it simultaneously. A successful result is synced to a temporary sibling, renamed atomically, and its directory synced. Restarts reuse matching results; a crash before publication can repeat inference. Replaced segments with changed size or mtime are analyzed again. To force a fresh run (e.g. after changing model weights), remove the corresponding sidecar. Retention should remove each sidecar with its segment.

## Reproduce the positive test

From the Go project directory, with `CAMVAULT_MODEL_DIR` set as above, use a temporary fixture directory on the mounted disk. The pinned upstream test image contains both a person and a car:

```sh
D=$(mktemp -d "${CAMVAULT_MODEL_DIR}/positive.XXXXXX")
curl -fLSs https://raw.githubusercontent.com/chuanqi305/MobileNet-SSD/bb17b6c3eef36d80be441ae8e5339be66e8e3b7a/images/004545.jpg -o "$D/frame.jpg"
hermes-heavy -- /usr/bin/ffmpeg -nostdin -loglevel error -loop 1 -i "$D/frame.jpg" -t 1 -vf scale=480:360 -threads 1 -c:v mpeg2video "$D/positive.ts"
hermes-heavy -- /usr/bin/env CAMVAULT_MODEL_DIR="$CAMVAULT_MODEL_DIR" CAMVAULT_TEST_TS="$D/positive.ts" /usr/bin/go test -count=1 -v analytics.go analytics_test.go
```
