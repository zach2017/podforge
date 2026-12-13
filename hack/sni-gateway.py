#!/usr/bin/env python3
"""A tiny stand-in for the Istio ingress gateway's SSH listener.

It terminates TLS, looks at the server name the client asked for (SNI) and
forwards the decrypted byte stream to the backend configured for that name -
which is what the per-pod `protocol: TLS, mode: SIMPLE` Gateway servers and
`tcp` VirtualService routes make Envoy do. Connections for unknown names are
dropped during the handshake.

Used by hack/e2e-containers.sh to exercise the exact client command
(`ssh -o ProxyCommand="openssl s_client ... -servername %h"`) without a cluster.

    sni-gateway.py --listen 127.0.0.1:12443 --cert tls.crt --key tls.key \\
        --route demo-0.ssh.podforge.localhost=127.0.0.1:12222
"""

import argparse
import socket
import ssl
import threading


def pump(src, dst):
    try:
        while True:
            data = src.recv(65536)
            if not data:
                break
            dst.sendall(data)
    except OSError:
        pass
    finally:
        for s in (src, dst):
            try:
                s.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass


def serve(conn, ctx, routes):
    try:
        tls = ctx.wrap_socket(conn, server_side=True)
    except (ssl.SSLError, OSError):
        conn.close()
        return
    backend = routes.get(getattr(tls, "podforge_sni", None))
    if backend is None:
        tls.close()
        return
    try:
        upstream = socket.create_connection(backend, timeout=5)
        upstream.settimeout(None)
    except OSError:
        tls.close()
        return
    threading.Thread(target=pump, args=(tls, upstream), daemon=True).start()
    pump(upstream, tls)
    tls.close()
    upstream.close()


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--listen", default="127.0.0.1:12443")
    ap.add_argument("--cert", required=True)
    ap.add_argument("--key", required=True)
    ap.add_argument("--route", action="append", default=[], metavar="HOSTNAME=HOST:PORT")
    args = ap.parse_args()

    routes = {}
    for route in args.route:
        name, target = route.split("=", 1)
        host, port = target.rsplit(":", 1)
        routes[name] = (host, int(port))

    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    ctx.load_cert_chain(args.cert, args.key)

    def on_sni(sock, server_name, _ctx):
        if server_name not in routes:
            return ssl.ALERT_DESCRIPTION_UNRECOGNIZED_NAME
        sock.podforge_sni = server_name
        return None

    ctx.sni_callback = on_sni

    host, port = args.listen.rsplit(":", 1)
    with socket.create_server((host, int(port))) as server:
        print(f"sni-gateway listening on {args.listen} for {sorted(routes)}", flush=True)
        while True:
            conn, _ = server.accept()
            threading.Thread(target=serve, args=(conn, ctx, routes), daemon=True).start()


if __name__ == "__main__":
    main()
