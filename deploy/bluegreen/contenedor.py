#!/usr/bin/env python3
"""Lee `docker inspect` por la entrada estándar. Nunca escribe nombres ni valores de variables.

revisar backend|backoffice               problemas que impedirían copiar el contenedor
opciones                                 límites y montajes, un argumento de `docker run` por línea
entorno FICHERO OVERRIDES [CLAVE=VALOR]  escribe el entorno (0600), con esos cambios
huella FICHERO CLAVE                     guarda la configuración, con las variables cifradas
comparar ANTES DESPUES OVERRIDES [CLAVE] compara dos huellas
activa CLAVE                             sale con 0 si la variable existe y no está vacía ni es 0
"""
import hashlib
import hmac
import json
import os
import re
import sys

IGNORAR = {"PATH", "HOME", "HOSTNAME"}
CLAVE = re.compile(r"[A-Za-z_][A-Za-z0-9_]*=")
DATOS_BOT = "/var/lib/herorestaurant"
# Lo que no se sabe copiar también se compara: si algo difiere, la versión nueva no se publica.
PROPIEDADES = ("NetworkMode", "RestartPolicy", "Memory", "MemorySwap", "MemoryReservation", "NanoCpus", "CpuQuota", "CpuPeriod",
               "CpuShares", "CpusetCpus", "PidsLimit", "ShmSize", "Ulimits", "CapAdd", "CapDrop", "Privileged", "SecurityOpt",
               "Devices", "ExtraHosts", "Dns", "GroupAdd", "Tmpfs", "Sysctls", "ReadonlyRootfs", "LogConfig")


def leer():
    return json.load(sys.stdin)[0]


def variables(c):
    pares = (v.split("=", 1) for v in c["Config"]["Env"] if "=" in v)
    return {k: v for k, v in pares if k not in IGNORAR}


def montajes(c):
    if "Mounts" not in c:
        sys.exit("el motor no informa de los montajes")
    return sorted([m.get("Type", ""), (m.get("Name") if m.get("Type") == "volume" else m.get("Source")) or "",
                   m["Destination"], bool(m.get("RW", True))] for m in c["Mounts"] or [])


def leer_overrides(ruta):
    if not os.path.exists(ruta):
        return {}
    with open(ruta, encoding="utf-8") as f:
        return dict(l.rstrip("\n").split("=", 1) for l in f if CLAVE.match(l))


def guardar(ruta, texto):
    fd = os.open(ruta, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        f.write(texto)


def salir_si(problemas):
    if problemas:
        sys.exit("\n".join("  - " + p for p in problemas))


def revisar(tipo):
    c, malo = leer(), []
    if not c["State"].get("Running"):
        malo.append("el contenedor no está en marcha")
    if c["HostConfig"].get("NetworkMode") != "host":
        malo.append("la red no es host")
    if any("\n" in v for v in c["Config"]["Env"]):
        malo.append("hay una variable con saltos de línea, que no se conservaría")
    for clase, origen, destino, _ in montajes(c):
        if clase not in ("volume", "bind") or not origen or ":" in origen + destino:
            malo.append(f"no se sabe copiar el montaje {destino}")
    if tipo == "backend":
        if c.get("Args"):
            malo.append("arranca con argumentos, que no se conservarían")
        faltan = {"DB_NAME", "DB_HOST", "DB_PORT", "PORT"} - variables(c).keys()
        if faltan:
            malo.append(f"faltan {len(faltan)} de las 4 variables imprescindibles")
        if not any(m[2] == DATOS_BOT and m[3] for m in montajes(c)):
            malo.append(f"el volumen de datos del bot no está en {DATOS_BOT}")
    salir_si(malo)


def opciones():
    c = leer()
    h = c["HostConfig"]
    for opcion, campo in (("--memory", "Memory"), ("--memory-swap", "MemorySwap")):
        if h.get(campo):
            print(f"{opcion}={h[campo]}")
    if h.get("NanoCpus"):
        print(f"--cpus={h['NanoCpus'] // 10**9}.{h['NanoCpus'] % 10**9:09d}")
    for _, origen, destino, escribe in montajes(c):
        print(f"--volume={origen}:{destino}" + ("" if escribe else ":ro"))


def entorno(ruta, overrides, *cambios):
    env = variables(leer()) | leer_overrides(overrides) | dict(c.split("=", 1) for c in cambios)
    guardar(ruta, "".join(f"{k}={v}\n" for k, v in env.items()))


def huella(ruta, ruta_clave):
    c = leer()
    if not os.path.exists(ruta_clave):
        guardar(ruta_clave, os.urandom(32).hex())
    with open(ruta_clave, encoding="utf-8") as f:
        clave = bytes.fromhex(f.read())
    env = {k: hmac.new(clave, v.encode(), hashlib.sha256).hexdigest() for k, v in variables(c).items()}
    propiedades = {k: c["HostConfig"].get(k) or None for k in PROPIEDADES} | {"User": c["Config"].get("User") or None}
    guardar(ruta, json.dumps({"env": env, "montajes": montajes(c), "propiedades": propiedades}))


def comparar(antes, despues, overrides, *cambios):
    with open(antes, encoding="utf-8") as f, open(despues, encoding="utf-8") as g:
        a, d = json.load(f), json.load(g)
    permitidas = leer_overrides(overrides).keys() | set(cambios)
    perdidas = a["env"].keys() - d["env"].keys()
    cambiadas = {k for k in a["env"].keys() & d["env"].keys() if a["env"][k] != d["env"][k]}
    malo = []
    if perdidas:
        malo.append(f"se han perdido {len(perdidas)} variables")
    if cambiadas - permitidas:
        malo.append(f"han cambiado {len(cambiadas - permitidas)} variables sin motivo")
    if a["montajes"] != d["montajes"]:
        malo.append("los montajes no son los mismos")
    malo += [f"no es igual {k}" for k, v in a["propiedades"].items() if d["propiedades"][k] != v]
    salir_si(malo)
    print(f"   {len(d['env'])} variables, {len(d['montajes'])} montajes, red y límites conservados"
          f" ({len(cambiadas)} variables cambiadas a propósito)")


def activa(clave):
    sys.exit(variables(leer()).get(clave, "").strip() in ("", "0"))


ORDENES = {f.__name__: f for f in (revisar, opciones, entorno, huella, comparar, activa)}
ORDENES[sys.argv[1]](*sys.argv[2:])
