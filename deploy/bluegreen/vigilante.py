#!/usr/bin/env python3
"""vigilante.py CARPETA WEB PANEL: pide la web y el panel unas 12 veces por segundo y cuenta los fallos.

Lo abre y lo cierra publicar.sh. Entra por el nginx de este servidor con una conexión nueva cada
vez, como un visitante. Deja el resumen en vigilante.json y cada fallo en vigilante.log.
"""
import http.client
import json
import os
import re
import signal
import socket
import ssl
import sys
import threading
import time

ESTADO, WEB, PANEL = sys.argv[1:4]
PUERTO = int(os.environ.get("NVC_VIGILANTE_PUERTO", "443"))
# nginx admite 20 peticiones por segundo y visitante: hay que quedarse por debajo.
POR_SEGUNDO = 12
cerrojo, total = threading.Lock(), {}


class Local(http.client.HTTPSConnection):
    def connect(self):
        s = socket.create_connection(("127.0.0.1", PUERTO), self.timeout)
        self.sock = self._context.wrap_socket(s, server_hostname=self.host)


def pedir(servidor, ruta, cdn=False):
    contexto = ssl.create_default_context()
    if not cdn:  # Solo va a 127.0.0.1: aquí se vigila que responda, no su certificado.
        contexto.check_hostname, contexto.verify_mode = False, ssl.CERT_NONE
    c = (http.client.HTTPSConnection if cdn else Local)(servidor, timeout=10, context=contexto)
    try:
        c.request("GET", ruta, headers={"User-Agent": "nvc-vigilante", "Connection": "close"})
        r = c.getresponse()
        return r.status, r.getheader("Location") or "", r.read().decode(errors="replace")
    except Exception as e:  # cualquier error de red es un fallo que hay que contar
        return type(e).__name__, "", ""
    finally:
        c.close()


def codigo_final(servidor, ruta, cdn):
    """Como un navegador, sigue las redirecciones de la propia web."""
    for _ in range(4):
        codigo, destino, _cuerpo = pedir(servidor, ruta, cdn)
        if codigo not in (301, 302, 308):
            return codigo
        ruta = destino.replace(f"https://{servidor}", "")
    return "bucle"


def elegir_rutas():
    rutas = [(WEB, r, False) for r in ("/", "/reservas", "/en/reservas", "/healthz", "/api/menus/sidebar", "/sitemap.xml")]
    rutas.append((PANEL, "/login", False))
    paginas = re.findall(rf"<loc>https://{re.escape(WEB)}(/[^<]+)</loc>", pedir(WEB, "/sitemap.xml")[2])
    for trozo in ("/menu/", "/platos/", "/vinos/"):
        rutas += [(WEB, r, False) for r in [p for p in paginas if trozo in p][:2]]
    if PUERTO == 443:
        rutas.append((WEB, "/reservas", True))
    return rutas


def vigilar(servidor, ruta, cdn, d, clave, cada):
    while True:
        t = time.time()
        codigo = codigo_final(servidor, ruta, cdn)
        dura = time.time() - t
        with cerrojo:
            d["n"] += 1
            d["max"] = max(d["max"], dura)
            d["codigos"][str(codigo)] = d["codigos"].get(str(codigo), 0) + 1
            if codigo != 200:
                d["fallos"] += 1
                with open(ESTADO + "/vigilante.log", "a", encoding="utf-8") as f:
                    f.write(f"{time.strftime('%d-%m %H:%M:%S')} {codigo} {clave}\n")
        time.sleep(max(0.0, cada - dura))


def resumen():
    with cerrojo:
        texto = json.dumps({"hora": time.time(), "peticiones": sum(d["n"] for d in total.values()),
                            "fallos": sum(d["fallos"] for d in total.values()), "rutas": total}, indent=1)
    with open(ESTADO + "/vigilante.json.nuevo", "w", encoding="utf-8") as f:
        f.write(texto)
    os.replace(ESTADO + "/vigilante.json.nuevo", ESTADO + "/vigilante.json")


def terminar(*_):
    resumen()
    os._exit(0)


signal.signal(signal.SIGTERM, terminar)
elegidas = elegir_rutas()
for s, r, por_cdn in elegidas:
    nombre = ("CDN " if por_cdn else "") + s.split(".")[0] + r
    total[nombre] = {"n": 0, "fallos": 0, "max": 0.0, "codigos": {}}
    threading.Thread(target=vigilar, args=(s, r, por_cdn, total[nombre], nombre, len(elegidas) / POR_SEGUNDO), daemon=True).start()
while True:
    resumen()
    time.sleep(1)
