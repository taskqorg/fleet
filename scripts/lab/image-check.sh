#!/bin/sh
# Decodes the picture of step gen, the first image of a Gemini generateContent reply (gen/output.json, inlineData) or
# the PNG an agent saved (gen/image.png), to $FLEET_OUTPUT_DIR/image.<ext> and writes image.json {width, height, alpha, profile, media_type}, read with ffprobe,
# for the example's checks (docs/designs/fleet-asset-pipelines.md §4).
set -eu
out=$FLEET_OUTPUT_DIR
python3 -I - "$FLEET_INPUT_DIR/gen/output.json" "$out" <<'PYTHON'
import base64, json, pathlib, subprocess, sys
reply, out = json.load(open(sys.argv[1])), pathlib.Path(sys.argv[2])
saved = pathlib.Path(sys.argv[1]).with_name('image.png')
if saved.exists():
    data = saved.read_bytes()
    if not data.startswith(b'\x89PNG\r\n\x1a\n'):
        sys.exit('gen/image.png is not a PNG')
    d = {'mimeType': 'image/png', 'data': base64.b64encode(data)}
else:
    parts = [p for c in reply.get('candidates', []) for p in c.get('content', {}).get('parts', []) if 'inlineData' in p]
    if not parts:
        sys.exit('the reply has no image')
    d = parts[0]['inlineData']
ext = {'image/png': 'png', 'image/jpeg': 'jpg', 'image/webp': 'webp'}.get(d['mimeType'])
if ext is None:
    sys.exit('unsupported image media type')
data = base64.b64decode(d['data'], validate=True)
(out / ('image.' + ext)).write_bytes(data)
# ffprobe reads the decoded bytes; missing metadata fails rather than becoming false or zero.
raw = subprocess.check_output(['ffprobe', '-v', 'error', '-protocol_whitelist', 'pipe', '-select_streams', 'v:0',
                               '-show_entries', 'stream=width,height,pix_fmt', '-of', 'json', 'pipe:0'], input=data)
meta = json.loads(raw)['streams'][0]
w, h, pixels = meta['width'], meta['height'], meta['pix_fmt']
if w <= 0 or h <= 0:
    sys.exit('missing or invalid decoded image metadata')
alpha = pixels.startswith(('rgba', 'argb', 'ya', 'yuva')) or pixels == 'pal8' and b'tRNS' in data
if pixels == 'argb':  # lossless WebP always decodes with alpha; its header (VP8L, or VP8X around it) says if it is used
    alpha = bool(data[24 if data[12:16] == b'VP8L' else 20] >> 4 & 1)
# An image without its own colour profile is sRGB (Gemini writes none); another profile is named only as embedded.
own = b'ICC_PROFILE\0' in data or b'iCCP' in data[:65536] or data[30:34] == b'ICCP'
profile = 'embedded' if own else 'sRGB IEC61966-2.1'
(out / 'image.json').write_text(json.dumps(dict(width=w, height=h, alpha=alpha, profile=profile, media_type=d['mimeType']))+'\n')
PYTHON
