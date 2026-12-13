"""Run from the repo root with TLS-enabled redis-server, redis-cli and openssl on PATH."""
import contextlib
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import time


def run(*args, **kwargs):
    return subprocess.run(args, check=True, text=True, **kwargs)


def ports(count):
    with contextlib.ExitStack() as stack:
        sockets = [stack.enter_context(socket.socket()) for _ in range(count)]
        for sock in sockets:
            sock.bind(("127.0.0.1", 0))
        return [sock.getsockname()[1] for sock in sockets]


def stop(process):
    process.terminate()
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait()


def wait_for(process, cmd, expected, log):
    for _ in range(150):
        if process.poll() is not None:
            raise RuntimeError(log.read_text())
        result = subprocess.run(cmd, text=True, capture_output=True, timeout=3)
        if result.returncode == 0 and expected in result.stdout:
            return
        time.sleep(0.1)
    raise RuntimeError(f"{cmd} did not return {expected}: {result.stderr} {log.read_text()}")


def matrix(root, group):
    listen = ports(7)
    cli = ["redis-cli", "--tls", "--cacert", str(root / "ca.pem")]
    with contextlib.ExitStack() as stack:
        for i, port in enumerate(listen[:4]):
            node = root / f"{group}-{i}"
            node.mkdir()
            log = node / "redis.log"
            args = ["redis-server", "--bind", "127.0.0.1", "--port", "0", "--tls-port", str(port),
                    "--tls-cert-file", str(root / "cert.pem"), "--tls-key-file", str(root / "server.key"),
                    "--tls-ca-cert-file", str(root / "ca.pem"), "--tls-auth-clients", "no",
                    "--tls-groups", group, "--tls-protocols", "TLSv1.3",
                    "--tls-ciphersuites", "TLS_AES_128_GCM_SHA256", "--save", "", "--logfile", str(log)]
            if i:
                args.extend(["--cluster-enabled", "yes", "--tls-cluster", "yes",
                             "--cluster-port", str(listen[i+3]), "--cluster-announce-ip", "127.0.0.1"])
            process = subprocess.Popen(args, cwd=node)
            stack.callback(stop, process)
            wait_for(process, [*cli, "-p", str(port), "ping"], "PONG", log)
        nodes = [f"127.0.0.1:{port}" for port in listen[1:4]]
        run(*cli, "--cluster", "create", *nodes, "--cluster-yes", timeout=60)
        for port in listen[1:4]:
            wait_for(process, [*cli, "-p", str(port), "cluster", "info"], "cluster_state:ok", log)
        run("go", "test", "-race", "./db/redis", "-run", "^TestRedisTLSRealServer$", "-count=1", "-v",
            env={**os.environ, "YCSB_TLS_TEST_CA": str(root / "ca.pem"), "YCSB_TLS_TEST_WRONG_CA": str(root / "other.pem"), "YCSB_TLS_TEST_GROUP": group,
                 "YCSB_TLS_TEST_SINGLE": f"127.0.0.1:{listen[0]}", "YCSB_TLS_TEST_CLUSTER": nodes[0]})

        # Exercise the documented CLI and its final report, including DB.Close.
        for mode, addr in (("single", f"127.0.0.1:{listen[0]}"), ("cluster", nodes[0])):
            cli_args = ["redis", "-P", "workloads/workloadc", "-p", "recordcount=32",
                        "-p", "operationcount=64", "-p", "threadcount=1", "-p", f"redis.mode={mode}",
                        "-p", f"redis.addr={addr}", "-p", f"redis.tls_ca={root / 'ca.pem'}",
                        "-p", f"redis.tls_groups={group}", "-p", "redis.tls_expected_suite=TLS_AES_128_GCM_SHA256"]
            for phase in ("load", "run"):
                result = run(root / "go-ycsb", phase, *cli_args, capture_output=True, timeout=30)
                prefix = "Redis TLS handshakes: "
                reports = [json.loads(line[len(prefix):]) for line in result.stdout.splitlines()
                           if line.startswith(prefix)]
                if len(reports) != 1:
                    raise AssertionError(f"{mode}/{phase}: missing or duplicate report: {result.stdout}")
                report = reports[0]
                count = report["latency"]["observations"]
                expected = f"TLS 1.3/{group}/TLS_AES_128_GCM_SHA256"
                if (count < (3 if mode == "cluster" else 1)
                        or report["negotiated_protocol_group_suite"] != {expected: count}
                        or report["tls_errors"] or report["tcp_errors"] or report["suite_mismatches"]):
                    raise AssertionError(f"{mode}/{phase}: {report}")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as temp:
        root = Path(temp)
        run("go", "build", "-o", root / "go-ycsb", "./cmd/go-ycsb")
        for name in ("ca", "other"):
            run("openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256",
                "-nodes", "-subj", f"/CN=YCSB test {name}", "-days", "1",
                "-keyout", f"{name}.key", "-out", f"{name}.pem",
                "-addext", "basicConstraints=critical,CA:TRUE", cwd=root)
        run("openssl", "req", "-new", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes",
            "-subj", "/CN=localhost", "-keyout", "server.key", "-out", "server.csr", cwd=root)
        (root / "extensions").write_text("subjectAltName=IP:127.0.0.1,DNS:localhost\nextendedKeyUsage=serverAuth,clientAuth\n")
        run("openssl", "x509", "-req", "-in", "server.csr", "-CA", "ca.pem", "-CAkey", "ca.key",
            "-CAcreateserial", "-days", "1", "-extfile", "extensions", "-out", "cert.pem", cwd=root)
        for group in ("X25519", "X25519MLKEM768"):
            matrix(root, group)
