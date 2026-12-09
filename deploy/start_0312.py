import json
import os
import subprocess

SRC = "sub2api-green-0311"
DST = "sub2api-green-0312"
IMAGE = "sub2api:0.2.28-GloryCode-0.3.12"
PORT = "18089"

insp = json.loads(subprocess.check_output(["docker", "inspect", SRC]))[0]
cfg = insp["Config"]
hc = insp["HostConfig"]

env_lines = []
for item in cfg.get("Env") or []:
    if item.startswith("PATH="):
        continue
    env_lines.append(item)

env_path = "/root/sub2api/.env-0312"
fd = os.open(env_path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
with os.fdopen(fd, "w") as fh:
    fh.write("\n".join(env_lines) + "\n")

cmd = [
    "docker", "run", "-d",
    "--name", DST,
    "--restart", (hc.get("RestartPolicy") or {}).get("Name") or "no",
    "--network", hc.get("NetworkMode") or "sub2api_sub2api-network",
    "-p", "127.0.0.1:%s:8080" % PORT,
]
for bind in hc.get("Binds") or []:
    cmd.extend(["-v", bind])
cmd.extend([
    "--env-file", env_path,
    "--health-cmd", "wget -q -T 5 -O /dev/null http://localhost:8080/health || exit 1",
    "--health-interval", "30s",
    "--health-timeout", "10s",
    "--health-retries", "3",
    "--health-start-period", "10s",
    IMAGE,
])

try:
    out = subprocess.check_output(cmd, stderr=subprocess.STDOUT).decode().strip()
    print("CONTAINER_ID=" + out)
finally:
    os.remove(env_path)

print("STARTED")
