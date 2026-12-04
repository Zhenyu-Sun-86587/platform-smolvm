"""Local DNS delegation and certificate issuer for the custom proxy KVM case."""

from socketserver import BaseRequestHandler, UDPServer
import struct
import subprocess
from threading import Thread


HOST = "machine.vanity.test"


def setup(keys, gateway, cleanup):
    def openssl(*args):
        subprocess.run(["openssl", *args], cwd=keys, check=True,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    openssl("req", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN=Fixture vanity intermediate",
            "-keyout", "vanity.key", "-out", "vanity.csr")
    (keys / "vanity.ext").write_text(
        f"basicConstraints=critical,CA:TRUE,pathlen:0\nkeyUsage=critical,keyCertSign,cRLSign\nnameConstraints=critical,permitted;DNS:{HOST}\n",
    )
    openssl("x509", "-req", "-in", "vanity.csr", "-CA", "ca.pem", "-CAkey", "ca.key", "-CAcreateserial",
            "-days", "1", "-extfile", "vanity.ext", "-out", "vanity.pem")
    proof = {}

    class DNS(BaseRequestHandler):
        def handle(self):
            query, listener = self.request
            if len(query) < 17 or int.from_bytes(query[4:6], "big") != 1:
                return
            labels, offset = [], 12
            while offset < len(query) and query[offset]:
                size = query[offset]
                if size > 63 or offset + size >= len(query):
                    return
                labels.append(query[offset + 1:offset + 1 + size])
                offset += size + 1
            end = offset + 5
            if end > len(query):
                return
            host = b".".join(labels).decode("ascii").lower()
            label, _, parent = host.partition(".")
            target = proof.get(host) or (proof.get("*." + parent) if label else None)
            count = bool(target)
            reply = query[:2] + struct.pack("!5H", 0x8180 if count else 0x8183, 1, count, 0, 0) + query[12:end]
            if target:
                encoded = b"".join(bytes([len(part)]) + part.encode("ascii") for part in target.rstrip(".").split(".")) + b"\0"
                reply += b"\xc0\x0c" + struct.pack("!HHIH", 5, 1, 1, len(encoded)) + encoded
            listener.sendto(reply, self.client_address)

    server = UDPServer(("127.0.0.1", 0), DNS)
    cleanup.callback(server.server_close)
    worker = Thread(target=server.serve_forever, daemon=True)
    worker.start()
    cleanup.callback(worker.join)
    cleanup.callback(server.shutdown)
    gateway["custom_domains"] = {
        "mode": "local_ca", "dns_verify_resolver": f"127.0.0.1:{server.server_address[1]}",
        "intermediate_cert_file": str(keys / "vanity.pem"), "intermediate_key_file": str(keys / "vanity.key"),
        "root_cert_file": str(keys / "ca.pem"),
    }
    return proof
