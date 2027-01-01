# Fake stash-box GraphQL: findScene(id) and findScenesBySceneFingerprints,
# answered from the JSON list of entries in a file that is re-read per request.
# submitFingerprint adds a line to DB_FILE.submitted.
# Usage: python3 -I fakebox.py BIND_ADDR PORT DB_FILE
import http.server
import json
import sys

DB = sys.argv[3]


def scene(s):
    return {"id": s["id"], "title": s.get("title"), "code": None, "details": None, "director": None,
            "duration": s.get("duration"), "date": s.get("date"), "production_date": None, "urls": [],
            "images": [], "studio": None, "tags": [],
            "performers": [{"performer": {"id": n, "name": n, "disambiguation": None, "aliases": [], "gender": "FEMALE", "urls": [],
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
        if "findScene(id" in text:
            s = next((x for x in db if x["id"] == var.get("id")), None)
            out = {"data": {"findVideo": scene(s) if s else None}}
        elif "findScenesBySceneFingerprints" in text:
            res = []
            for group in var.get("fingerprints", []):
                hs = {(f["algorithm"].upper(), f["hash"].lower()) for f in group}
                res.append([scene(x) for x in db if any((f["algorithm"].upper(), f["hash"].lower()) in hs
                                                        for f in x.get("fingerprints", []))])
            out = {"data": {"findVideosByVideoFingerprints": res}}
        elif "submitFingerprint(input" in text:
            with open(DB + ".submitted", "a") as f:
                f.write(json.dumps(var["input"]) + "\n")
            out = {"data": {"submitFingerprint": True}}
        else:
            out = {"errors": [{"message": "fake: unsupported"}]}
        data = json.dumps(out).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *a):
        pass


http.server.HTTPServer((sys.argv[1], int(sys.argv[2])), H).serve_forever()
