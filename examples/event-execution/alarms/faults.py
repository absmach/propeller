"""Loopback-only fault injection. No secrets or request bodies are logged."""

import json
import socket
import socketserver
import ssl
import struct
import threading
from contextlib import contextmanager, suppress
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit


@contextmanager
def serve(server):
    with server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield server
        finally:
            server.shutdown()
            thread.join()


class AtomReply(BaseHTTPRequestHandler):
    def do_GET(self):
        proxy = self.server
        if self.path == "/app/list" and proxy.hidden:
            self.send_error(503)
            return
        body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        upstream = HTTPConnection("127.0.0.1", proxy.port, timeout=10)
        try:
            upstream.request(
                self.command,
                self.path,
                body,
                {"Authorization": self.headers.get("Authorization", ""), "Content-Type": "application/json"},
            )
            response = upstream.getresponse()
            data = response.read()
            if self.path == "/app/write":
                key = json.loads(body)["writes"][0]["values"]["businessKey"]
                proxy.posts.append((key, response.status))
                if response.status == 200 and key == proxy.drop:
                    # Lose the first receipt and keep verification unavailable
                    # until the test sees durable uncertainty and stops Manager.
                    proxy.drop, proxy.hidden = None, True
                    self.close_connection = True
                    return
            self.send_response(response.status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            # A Manager shutdown can cancel a pending authority lookup.
            with suppress(BrokenPipeError, ConnectionResetError):
                self.wfile.write(data)
        finally:
            upstream.close()

    do_POST = do_GET

    def log_message(self, *args):
        pass


def atom_proxy(stack, url):
    proxy = stack.enter_context(serve(ThreadingHTTPServer(("127.0.0.1", 0), AtomReply)))
    proxy.port = urlsplit(url).port
    proxy.url = f"http://127.0.0.1:{proxy.server_port}"
    proxy.posts, proxy.drop, proxy.hidden = [], None, False
    return proxy


def frame(sock):
    with sock.makefile("rb") as stream:
        prefix = stream.read(8)
        header, body = struct.unpack("!II", prefix)
        assert 0 < header <= 128 * 1024 and body <= 16 * 1024 * 1024
        raw = stream.read(header + body)
        assert len(raw) == header + body
        return prefix + raw, json.loads(raw[:header]), raw[header:]


class LateReply(socketserver.BaseRequestHandler):
    def handle(self):
        relay = self.server
        self.request.settimeout(20)
        with (
            relay.front.wrap_socket(self.request, server_side=True) as client,
            socket.create_connection(relay.target, timeout=20) as sock,
            relay.back.wrap_socket(sock, server_hostname="worker.test") as worker,
        ):
            request, header, _ = frame(client)
            worker.sendall(request)
            response, reply, result = frame(worker)
            if header["method"] == "invoke" and relay.delay:
                assert reply["status"] == "completed" and result == b"true"
                relay.delay = False
                relay.run = header["attempt"]["runId"]
                relay.waiting.set()
                assert relay.release.wait(12)
            client.sendall(response)


def worker_proxy(stack, site, port):
    relay = stack.enter_context(serve(socketserver.ThreadingTCPServer(("127.0.0.1", 0), LateReply)))
    relay.target = ("127.0.0.1", port)
    relay.waiting, relay.release, relay.delay = threading.Event(), threading.Event(), False
    for attr, name, purpose in (
        ("front", "worker", ssl.Purpose.CLIENT_AUTH),
        ("back", "manager", ssl.Purpose.SERVER_AUTH),
    ):
        peer = "manager.pem" if name == "worker" else "worker.pem"
        ctx = ssl.create_default_context(purpose, cafile=str(site.dir / peer))
        ctx.verify_flags |= ssl.VERIFY_X509_PARTIAL_CHAIN
        ctx.verify_mode = ssl.CERT_REQUIRED
        ctx.minimum_version = ssl.TLSVersion.TLSv1_3
        ctx.load_cert_chain(site.dir / f"{name}.pem", site.dir / f"{name}.key")
        setattr(relay, attr, ctx)
    relay.address = f"127.0.0.1:{relay.server_address[1]}"
    return relay
