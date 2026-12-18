# Second stage of reset.sh: scan what was staged after the first scan, then
# link and title videos. Usage: python3 -I setup.py credentials.env FIXTURE
import json
import sys
import time
import urllib.request

env = dict(line.strip().split("=", 1) for line in open(sys.argv[1]) if "=" in line)
fixture = sys.argv[2]
URL, TOKEN = env["COVE_URL"], env["COVE_API_TOKEN"]


def req(method, path, body=None):
    data = json.dumps(body).encode() if body is not None else None
    r = urllib.request.Request(URL + path, data=data, method=method)
    r.add_header("Content-Type", "application/json")
    r.add_header("Authorization", "Bearer " + TOKEN)
    with urllib.request.urlopen(r, timeout=30) as resp:
        raw = resp.read()
        return json.loads(raw) if raw else None


def scan(paths):
    job = req("POST", "/api/metadata/scan", {"paths": paths, "scanGeneratePhashes": True,
                                             "scanGenerateMd5": True, "scanGenerateCovers": False})["jobId"]
    for _ in range(120):
        status = req("GET", "/api/jobs/" + job)["status"]
        if status == "completed":
            return
        if status in ("failed", "cancelled"):
            sys.exit("scan " + status)
        time.sleep(1)
    sys.exit("second scan did not finish in 2 minutes")


def videos():
    by = {}
    for v in req("POST", "/api/videos/find", {"findFilter": {"perPage": 100, "page": 1}})["items"]:
        full = req("GET", "/api/videos/%d" % v["id"])
        for f in full["files"]:
            by.setdefault(f["basename"], full["id"])
    return by


def remote(name, by, rid):
    req("PUT", "/api/videos/%d" % by[name], {"remoteIds": [{"endpoint": "https://stashdb.org/graphql", "remoteId": rid}]})


if fixture == "seeded":
    scan(["/media/d", "/media/e", "/media/f", "/media/g"])
    by = videos()
    for name in ("charlie.mp4", "delta.mp4"):
        remote(name, by, "11111111-2222-3333-4444-555555555555")
    for name in ("echo.mp4", "foxtrot.mp4"):
        req("PUT", "/api/videos/%d" % by[name], {"title": "Same Scene Title", "date": "2024-05-06"})
else:
    scan(["/media/m"])
    by = videos()
    for name in ("alpha.mp4", "alpha-low.mp4"):
        remote(name, by, "aaaaaaaa-0000-0000-0000-000000000001")
    for name in ("charlie.mp4", "charlie-low.mp4"):
        remote(name, by, "cccccccc-0000-0000-0000-000000000003")
print("setup:", fixture, "done")
