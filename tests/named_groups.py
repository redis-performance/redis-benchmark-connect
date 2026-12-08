"""Run against a TLS-enabled Redis with tls-groups and OpenSSL 3.5+."""
import json
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import time

CLIENT, SERVER = map(lambda arg: str(Path(arg).resolve()), sys.argv[1:])
SUITE = "TLS_AES_128_GCM_SHA256"
GROUPS = ("X25519", "X25519MLKEM768")


def exercise(root, group, other):
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    command = [SERVER, "--bind", "127.0.0.1", "--port", "0", "--tls-port", str(port),
               "--tls-protocols", "TLSv1.3", "--tls-groups", group, "--tls-ciphersuites", SUITE,
               "--tls-cert-file", "cert.pem", "--tls-key-file", "key.pem", "--tls-ca-cert-file", "cert.pem",
               "--tls-auth-clients", "no", "--save", ""]
    with (root / "server.log").open("a") as log, subprocess.Popen(command, cwd=root, stdout=log, stderr=log) as server:
        try:
            deadline = time.monotonic() + 10
            while True:
                if server.poll() is not None or time.monotonic() > deadline:
                    raise RuntimeError((root / "server.log").read_text())
                try:
                    with socket.create_connection(("127.0.0.1", port), timeout=.2):
                        break
                except OSError:
                    time.sleep(.05)
            for mode, offer, suite, flags in (
                ("sequential", group, SUITE, []), ("parallel", group, SUITE, ["--parallel", "--parallelism", "3"]),
                ("unverified", group, SUITE, ["--tlsSkipVerify"]),
                ("resume", group, SUITE, ["--tls-resume"]), ("mismatch", other, SUITE, []),
                ("suite", group, "TLS_AES_256_GCM_SHA384", []), ("auth", group, SUITE, ["--password", "test-only"]),
            ):
                p = subprocess.run([CLIENT, "--ip", "127.0.0.1", "--port", str(port), "--tls", "--caCertFile",
                                    "cert.pem", "--tlsVersion", "1.3", "--tls-groups", offer,
                                    "--tls-expected-suite", suite, "--numConnections", "12", "--hello",
                                    "--json-out-file", "result.json", *flags], cwd=root, capture_output=True, timeout=30)
                data = json.loads((root / "result.json").read_text())
                h = data["tls_handshakes"]
                failure = {"mismatch": "tls", "suite": "suite_validation", "auth": "AUTH"}.get(mode)
                assert (p.returncode != 0) == bool(failure), (mode, p.stderr)
                assert data["failures_by_phase"] == ({failure: 12} if failure else {}), data
                successes = 0 if failure else 12
                assert data["successful_connections"] == successes
                assert f"Established {successes} TLS connections in ".encode() in p.stdout
                assert data["authentication_requested"] == (mode == "auth")
                assert data["verification_enabled"] == (mode != "unverified")
                assert data["requested_tls_groups"] == offer
                if mode == "mismatch":
                    assert (h["observations"], h["failed"]) == (0, 12), h
                    continue
                actual = h["first_observed_connection"]
                assert (actual["protocol"], actual["group"], actual["cipher"], actual["certificate_verification"]) == (
                    "TLS 1.3", group, SUITE, "unverified" if mode == "unverified" else "verified"), actual
                resumed = 11 if mode == "resume" else 0
                assert (h["full"], h["resumed"], h["failed"]) == (12 - resumed, resumed, 0), h
                assert sum(row["observations"] for row in h["seconds"]) == 12, h
        finally:
            server.terminate()


with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp)
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                    "-subj", "/CN=localhost", "-addext", "subjectAltName=IP:127.0.0.1", "-keyout", "key.pem",
                    "-out", "cert.pem"], cwd=root, check=True, capture_output=True)
    for i, group in enumerate(GROUPS):
        exercise(root, group, GROUPS[1-i])
