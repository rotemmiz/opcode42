"""Serve fixed upstream HTTPS names locally without opening upstream connections."""

from contextlib import contextmanager
import ssl
import subprocess

from v2_bootstrap_fixture import FixtureHTTPHandler, loopback_http


@contextmanager
def loopback_tls_proxy(state, hosts, handler):
    certificate, key, config = (state / name for name in ("cert.pem", "cert-key.pem", "cert.conf"))
    config.write_text("[req]\nprompt=no\ndistinguished_name=dn\nx509_extensions=extensions\n"
                      "[dn]\nCN=V2 provider fixture\n[extensions]\nbasicConstraints=critical,CA:TRUE\n"
                      "subjectAltName=" + ",".join("DNS:" + host for host in hosts) + "\n")
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                    "-config", str(config), "-keyout", str(key), "-out", str(certificate)],
                   check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(certificate, key)
    allowed = {host + ":443" for host in hosts}

    class Proxy(FixtureHTTPHandler):
        def do_CONNECT(self):
            if self.path not in allowed:
                self.reply(403, {})
                return
            self.send_response(200, "Connection established")
            self.end_headers()
            with tls.wrap_socket(self.connection, server_side=True) as secure:
                handler(secure, self.client_address, self.server)

    with loopback_http(Proxy) as proxy:
        yield {"HTTP_PROXY": proxy, "HTTPS_PROXY": proxy, "NO_PROXY": "127.0.0.1",
               "NODE_EXTRA_CA_CERTS": str(certificate), "SSL_CERT_FILE": str(certificate)}
