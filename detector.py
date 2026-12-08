"""CPU detector. Internal interface: model directory, segment paths -> ordered JSON lines."""
import json
import math
from pathlib import Path
import subprocess
import sys

import cv2
import numpy as np


def load_model(model):
    cv2.setNumThreads(1)
    net = cv2.dnn.readNetFromCaffe(str(model / 'deploy.prototxt'),
                                  str(model / 'mobilenet_iter_73000.caffemodel'))
    net.setPreferableBackend(cv2.dnn.DNN_BACKEND_OPENCV)
    net.setPreferableTarget(cv2.dnn.DNN_TARGET_CPU)
    return net


def detect(segment, net):
    # TS PTS is relative; duration, unlike wall time, is available from the media.
    raw = subprocess.check_output([
        '/usr/bin/ffprobe', '-v', 'error', '-protocol_whitelist', 'file,pipe',
        '-f', 'mpegts', '-show_entries', 'format=duration', '-of', 'csv=p=0', segment])
    duration = float(raw)
    if not math.isfinite(duration) or duration <= 0:
        raise ValueError('invalid probed media duration')
    args = ['/usr/bin/ffmpeg', '-nostdin', '-v', 'error', '-xerror', '-threads', '1',
            '-protocol_whitelist', 'file,pipe', '-f', 'mpegts', '-i', segment, '-map', '0:v:0',
            '-filter_threads', '1', '-vf', 'setpts=PTS-STARTPTS,fps=1:round=up,scale=300:300',
            '-pix_fmt', 'bgr24', '-threads', '1', '-f', 'rawvideo', 'pipe:1']
    samples, events = 0, []
    with subprocess.Popen(args, stdout=subprocess.PIPE) as proc:
        try:
            while frame := proc.stdout.read(300 * 300 * 3):
                image = np.frombuffer(frame, np.uint8).reshape((300, 300, 3))
                net.setInput(cv2.dnn.blobFromImage(image, 0.007843, (300, 300), (127.5,) * 3))
                for _, cls, score, *coords in net.forward().reshape(-1, 7):
                    label = {7: 'car', 15: 'person'}.get(int(cls))
                    if label and score >= 0.5:
                        box = np.clip(coords, 0, 1).tolist()
                        if box[2] > box[0] and box[3] > box[1]:
                            events.append(dict(sample=samples, label=label, confidence=float(score), box=box))
                samples += 1
        finally:
            proc.stdout.close()
        if proc.wait() or not samples:
            raise RuntimeError('segment decoding failed or yielded zero samples')
    return dict(samples=samples, events=events, duration_seconds=duration)


def main(model, segments):
    net = load_model(Path(model))
    failed = False
    for path in segments:
        try:
            record = json.dumps(dict(path=path, report=detect(path, net)), allow_nan=False)
        except Exception as exc:
            failed = True
            record = json.dumps(dict(path=path, error=str(exc)))
        print(record, flush=True)
    return int(failed)


if __name__ == '__main__':
    sys.exit(main(sys.argv[1], sys.argv[2:]))
