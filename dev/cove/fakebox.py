# Fake stash-box GraphQL, for Cove and Stash: scenes by id and fingerprint, and
# performers, studios and tags by id and name, answered from the JSON list of
# entries in a file that is re-read per request. An entry without a "kind" is a
# scene; its tags, studio and people are ids of other entries.
# submitFingerprint adds a line to DB_FILE.submitted. A GET gives a picture.
# Usage: python3 -I fakebox.py BIND_ADDR PORT DB_FILE
import http.server
import json
import struct
import sys
import zlib

DB = sys.argv[3]


def png():
    def chunk(kind, data):
        return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))
    rows = b"".join(b"\0" + bytes((x * 4, y * 4, 128)) for y in range(64) for x in range(1))
    return b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", 1, 64, 8, 2, 0, 0, 0)) + chunk(b"IDAT", zlib.compress(rows)) + chunk(b"IEND", b"")


def pictures(x):
    return [{"id": "i" + x["id"], "url": f"http://{sys.argv[1]}:{sys.argv[2]}/{x['id']}.png", "width": 1, "height": 64}] if x.get("image") else []


def links(x):
    return [{"url": u, "type": "HOME"} for u in x.get("urls", [])]


def tag(x, db):
    return {"id": x["id"], "name": x["name"], "description": x.get("description"), "aliases": x.get("aliases", []), "category": None}


def studio(x, db):
    parent = entry(db, "studio", x.get("parent"))
    return {"id": x["id"], "name": x["name"], "aliases": x.get("aliases", []), "urls": links(x), "images": pictures(x),
            "parent": {"id": parent["id"], "name": parent["name"]} if parent else None}


def performer(x, db):
    return {"id": x["id"], "name": x["name"], "disambiguation": None, "aliases": x.get("aliases", []), "gender": x.get("gender"),
            "deleted": False, "merged_ids": [], "merged_into_id": None, "urls": links(x), "images": pictures(x),
            "birth_date": x.get("birth_date"), "death_date": None, "ethnicity": None, "country": x.get("country"),
            "eye_color": x.get("eye_color"), "hair_color": None, "height": x.get("height"),
            "measurements": {"band_size": None, "cup_size": None, "waist": None, "hip": None}, "breast_type": None,
            "career_start_year": None, "career_end_year": None, "tattoos": [], "piercings": []}


SHOWN = {"tag": tag, "studio": studio, "performer": performer}


def entry(db, kind, id=None, name=None):
    for x in db:
        if x.get("kind", "scene") == kind and ((id and x["id"] == id) or (name and "name" in x and name.lower() in [x["name"].lower()] + [a.lower() for a in x.get("aliases", [])])):
            return x


def named(db, kind, ids):
    return [SHOWN[kind](x, db) for x in (entry(db, kind, i) for i in ids) if x]


def scene(s, db):
    return {"id": s["id"], "title": s.get("title"), "code": None, "details": s.get("details"), "director": None,
            "duration": s.get("duration"), "date": s.get("date"), "production_date": None, "urls": [],
            "images": [], "studio": next(iter(named(db, "studio", [s.get("studio")])), None), "tags": named(db, "tag", s.get("tags", [])),
            "performers": [{"as": None, "performer": p} for p in named(db, "performer", s.get("people", []))] + [{"performer": {"id": n, "name": n, "disambiguation": None, "aliases": [], "gender": "FEMALE", "urls": [],
                                          "images": [], "birth_date": None, "merged_ids": []}} for n in s.get("performers", [])],
            "fingerprints": s.get("fingerprints", [])}


def body_of(h):
    if h.headers.get("Transfer-Encoding", "").lower() != "chunked":
        return h.rfile.read(int(h.headers.get("Content-Length", 0))).decode()
    chunks = []
    while True:
        size = int(h.rfile.readline().strip(), 16)
        if size == 0:
            h.rfile.readline()
            return b"".join(chunks).decode()
        chunks.append(h.rfile.read(size))
        h.rfile.readline()


class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        q = json.loads(body_of(self))
        text = q.get("Query") or q.get("query") or ""
        var = q.get("Variables") or q.get("variables") or {}
        db = json.load(open(DB))
        asked = next((k for k in SHOWN if f"find{k.capitalize()}(" in text), None)
        searched = next((k for k in SHOWN if f"search{k.capitalize()}(" in text), None)
        if "findScene(id" in text:
            s = entry(db, "scene", var.get("id"))
            out = {"data": {"findVideo" if "findVideo:" in text else "findScene": scene(s, db) if s else None}}
        elif "searchScene(" in text:
            s = entry(db, "scene", var.get("term"))
            out = {"data": {"searchVideo" if "searchVideo:" in text else "searchScene": [scene(s, db)] if s else []}}
        elif "queryTags(" in text:
            i = var.get("input", {})
            xs = [tag(x, db) for x in [entry(db, "tag", None, i.get("name") or i.get("names"))] if x]
            out = {"data": {"queryTags": {"count": len(xs), "tags": xs}}}
        elif asked:
            x = entry(db, asked, var.get("id"), var.get("name"))
            out = {"data": {f"find{asked.capitalize()}": SHOWN[asked](x, db) if x else None}}
        elif searched:
            # A search takes an id as well.
            x = entry(db, searched, var.get("term"), var.get("term"))
            out = {"data": {f"search{searched.capitalize()}": [SHOWN[searched](x, db)] if x else []}}
        elif "findScenesBySceneFingerprints" in text:
            res = []
            for group in var.get("fingerprints", []):
                hs = {(f["algorithm"].upper(), f["hash"].lower()) for f in group}
                res.append([scene(x, db) for x in db if any((f["algorithm"].upper(), f["hash"].lower()) in hs
                                                        for f in x.get("fingerprints", []))])
            out = {"data": {"findVideosByVideoFingerprints" if "findVideosByVideoFingerprints:" in text else "findScenesBySceneFingerprints": res}}
        elif "submitFingerprint(input" in text:
            with open(DB + ".submitted", "a") as f:
                f.write(json.dumps(var["input"]) + "\n")
            out = {"data": {"submitFingerprint": True}}
        else:
            print("unsupported:", text, flush=True)
            out = {"errors": [{"message": "fake: unsupported"}]}
        self.answer("application/json", json.dumps(out).encode())

    def do_GET(self):
        self.answer("image/png", png())

    def answer(self, kind, data):
        self.send_response(200)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *a):
        pass


http.server.HTTPServer((sys.argv[1], int(sys.argv[2])), H).serve_forever()
