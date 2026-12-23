"""Проверка примеров TASK-065. Только память процесса, без транспорта и данных 1С."""
import json
import struct
import unittest
from hashlib import sha256
from pathlib import Path

HERE = Path(__file__).resolve()
V = json.loads((HERE.parents[1] / "evidence/vectors.json").read_text(encoding="utf-8"))
TYPES = ("HELLO WELCOME RESUME STATE SYNCED READY REQUEST RESULT ACK PING PONG "
         "ERROR CLOSE CLOSED PROGRESS BOUND").split()
HEADER = struct.Struct(">4sBBHIIII")
K = ("operation_id", "delivery_id", "origin", "fp")
NORMAL, RECONNECT = V["normal"], V["reconnect"]
HELLO, REQUEST, RESULT, ACK = (NORMAL[i]["payload"] for i in (0, 5, 8, 9))
LIMITS = HELLO["limits"]


def encode(value):
    # Порядок ключей зафиксирован только для этих векторов.
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"), sort_keys=True).encode()


def digest(value):
    return sha256(encode(value)).hexdigest()


def unique(items):
    if len(dict(items)) != len(items):
        raise ValueError("duplicate key")
    return dict(items)


def decode(frames, kind, expected_seq):
    """Одно собранное сообщение. На вход поданы границы кадров, не буфер Windows."""
    cap = {"REQUEST": LIMITS["request"], "RESULT": LIMITS["result"] + 4096}
    maximum = cap.get(kind, LIMITS["control"])
    block = LIMITS["fragment"]
    data = bytearray()
    total = None
    for frame in frames:
        if len(frame) < HEADER.size:
            raise ValueError("short header")
        tag, major, code, flags, seq, length, off, size = HEADER.unpack_from(frame)
        if (tag, major, code, flags) != (b"MCPD", 1, TYPES.index(kind) + 1, 0):
            raise ValueError("protocol")
        if not 0 < length <= maximum:
            raise ValueError("limit")
        if total is None:
            total = length
        if (seq != expected_seq or length != total or off != len(data) or off >= total
                or size != min(block, total - off) or len(frame) != HEADER.size + size):
            raise ValueError("bad fragment")
        data.extend(frame[HEADER.size:])
    if len(data) != total:
        raise ValueError("incomplete")
    return json.loads(data.decode("utf-8"), object_pairs_hook=unique)


def frames(raw, kind="REQUEST", seq=3):
    block = LIMITS["fragment"]
    for off in range(0, len(raw), block):
        chunk = raw[off:off + block]
        yield HEADER.pack(b"MCPD", 1, TYPES.index(kind) + 1, 0, seq,
                          len(raw), off, len(chunk)) + chunk


def admission(hello, occupied=False, saved=HELLO, provisional=False):
    if hello["minor"] != 0:
        return "incompatible_version"
    caps = set(HELLO["required"])
    if not caps <= set(hello["caps"]) or not set(hello["required"]) <= caps:
        return "missing_capability"
    if saved is None:
        return "access_denied" if hello["resume"] else "ok"
    if not hello["resume"] and not provisional:
        return "access_denied"
    if any(hello[f] != saved[f] for f in ("binding_id", "principal_id", "database_id", "channel")):
        return "access_denied"
    return "channel_busy" if occupied else "ok"


def bound(hello, welcome, saved_proxy):
    if (hello["resume"] != (saved_proxy is not None)
            or hello["binding_id"] != welcome["binding_id"]
            or hello["attempt"] != welcome["attempt"]
            or (saved_proxy is not None and saved_proxy != welcome["proxy_id"])):
        return None
    return {f: welcome[f] for f in ("binding_id", "generation", "proxy_id")}


def acknowledge(packet, generation, committed_digest):
    """Условия ACK одной операции. Проверка только для уже выбранной привязки."""
    return (generation == packet["generation"]
            and all(packet[f] == REQUEST[f] for f in K)
            and packet["body"]["id"] == REQUEST["operation_id"]
            and committed_digest == packet["digest"] == digest(packet["body"]))


class Vectors(unittest.TestCase):
    def test_wire(self):
        self.assertEqual(HEADER.size, 24)
        for series in V.values():
            seq = {"T": 0, "P": 0}
            for row in series:
                src = row["src"]
                seq[src] += 1
                raw = bytes.fromhex(row["header"]) + encode(row["payload"])
                self.assertEqual(decode([raw], row["type"], seq[src]), row["payload"])

    def test_query(self):
        catalog = json.loads((HERE.parents[6] / "go-proxy/catalog.json").read_text("utf-8-sig"))
        tool = next(t for t in catalog if t["name"] == "execute_query")
        fields = tool["validationSchema"]["properties"]
        values = {k: v["default"] for k, v in fields.items() if v.get("default") is not None}
        values.update(query="ВЫБРАТЬ 42 КАК Ответ", params={})
        job = REQUEST["job"]
        self.assertEqual(job["params"], values)
        self.assertEqual(job["id"], REQUEST["operation_id"])
        self.assertEqual(digest(dict(params=values, tool=tool["name"])), REQUEST["fp"])
        self.assertNotEqual(digest(dict(params=dict(values, limit=1), tool=tool["name"])), REQUEST["fp"])

    def test_owner(self):
        self.assertEqual(admission(HELLO, saved=None), "ok")
        for field in ("binding_id", "database_id", "principal_id", "channel"):
            self.assertEqual(admission(dict(RECONNECT[0]["payload"], **{field: "other"})), "access_denied")
        self.assertEqual(admission(RECONNECT[0]["payload"], occupied=True), "channel_busy")
        self.assertEqual(admission(RECONNECT[0]["payload"]), "ok")

    def test_automatic_registration(self):
        self.assertEqual([x["type"] for x in NORMAL[:5]],
                         ["HELLO", "WELCOME", "BOUND", "SYNCED", "READY"])
        welcome = NORMAL[1]["payload"]
        self.assertEqual(bound(HELLO, welcome, None), NORMAL[2]["payload"])
        self.assertNotIn("pending", NORMAL[2]["payload"])
        self.assertEqual(admission(HELLO, provisional=True), "ok")
        self.assertEqual(admission(HELLO), "access_denied")
        self.assertIsNone(bound(HELLO, dict(welcome, attempt="stale"), None))

    def test_profile_loss(self):
        hello, welcome = [x["payload"] for x in RECONNECT[:2]]
        self.assertNotIn("pending", hello)
        self.assertEqual(admission(hello, saved=None), "access_denied")
        self.assertEqual(admission(hello, provisional=True), "ok")
        self.assertIsNone(bound(hello, welcome, None))
        self.assertIsNone(bound(hello, welcome, "other"))
        self.assertIsNone(bound(hello, dict(welcome, binding_id="other"), welcome["proxy_id"]))

    def test_version(self):
        hello, error = V["incompatible"]
        self.assertEqual(admission(hello["payload"]), error["payload"]["code"])
        self.assertEqual(admission(dict(HELLO, required=["zip"])), "missing_capability")
        self.assertEqual(admission(dict(HELLO, caps=["binding"])), "missing_capability")
        self.assertEqual(admission(dict(HELLO, caps=HELLO["caps"] + ["future"]), saved=None), "ok")

    def test_fragments(self):
        # Валидный REQUEST размером ровно 9000 байт.
        more = dict(REQUEST["job"]["params"], params={"note": ""})
        obj = dict(REQUEST, job=dict(REQUEST["job"], params=more))
        more["params"]["note"] = "x" * (9000 - len(encode(obj)))
        obj["fp"] = digest(dict(tool=obj["job"]["tool"], params=more))
        a, b, c = frames(encode(obj))
        self.assertEqual([len(x) - 24 for x in (a, b, c)], [4096, 4096, 808])
        self.assertEqual(decode([a, b, c], "REQUEST", 3), obj)
        for bad in ([a, c], [a, a, b, c], [b, a, c], [a, b], [a, b, c[:-1]], [a, b, c, c]):
            with self.assertRaises(ValueError):
                decode(bad, "REQUEST", 3)
        for index in (0, 4, 5, 7, 11, 15, 19, 23):
            changed = bytearray(b)
            changed[index] ^= 1
            with self.assertRaises(ValueError):
                decode([a, changed, c], "REQUEST", 3)

    def test_bounds(self):
        for kind in ("REQUEST", "RESULT", "PING"):
            cap = {"REQUEST": 1048576, "RESULT": 4198400, "PING": 16384}[kind]
            raw = b'{"a":"' + b"x" * (cap - 8) + b'"}'
            self.assertEqual(len(decode(frames(raw, kind), kind, 3)["a"]), cap - 8)
            with self.assertRaisesRegex(ValueError, "limit"):
                decode(frames(raw + b" ", kind), kind, 3)
        for bad in (b'{"id":1,"id":2}', b'{"a":"\xff"}', b'{}{}', b'\xef\xbb\xbf{}'):
            with self.assertRaises(ValueError):
                decode(frames(bad), "REQUEST", 3)

    def test_receipt(self):
        gen = REQUEST["generation"]
        self.assertEqual(REQUEST["origin"], gen)
        self.assertFalse(acknowledge(RESULT, gen, None))
        self.assertTrue(acknowledge(RESULT, gen, ACK["digest"]))
        self.assertEqual(ACK, {k: v for k, v in RESULT.items() if k != "body"})
        for key in (*K, "generation", "digest"):
            self.assertFalse(acknowledge(dict(RESULT, **{key: "x"}), gen, ACK["digest"]))
        changed = dict(RESULT["body"], data=[])
        self.assertFalse(acknowledge(dict(RESULT, body=changed), gen, ACK["digest"]))

    def test_reconnect(self):
        self.assertEqual([x["type"] for x in RECONNECT],
                         ["HELLO", "WELCOME", "BOUND", "RESUME", "RESULT", "ACK", "SYNCED", "READY"])
        hello, welcome, reply, resume, result, ack = [x["payload"] for x in RECONNECT[:6]]
        expected = bound(hello, welcome, NORMAL[1]["payload"]["proxy_id"])
        self.assertEqual({k: v for k, v in reply.items() if k != "pending"}, expected)
        gen = welcome["generation"]
        self.assertNotEqual(gen, REQUEST["generation"])
        self.assertEqual(hello["attempt"], welcome["attempt"])
        self.assertNotEqual(HELLO["attempt"], welcome["attempt"])
        self.assertEqual(reply["pending"], {k: REQUEST[k] for k in K})
        self.assertEqual(resume, dict(reply["pending"], generation=gen))
        self.assertFalse(acknowledge(RESULT, gen, ACK["digest"]))
        self.assertTrue(acknowledge(result, gen, ACK["digest"]))
        self.assertEqual(ack, dict(ACK, generation=gen))
        for cut in (8, 9):  # Сохранённое тело до отправки или уже принятый RESULT без ACK.
            trace = NORMAL[:cut] + RECONNECT
            self.assertEqual(sum(m["type"] == "REQUEST" for m in trace), 1)
            self.assertEqual({m["payload"]["digest"] for m in trace if m["type"] == "RESULT"},
                             {ACK["digest"]})


if __name__ == "__main__":
    unittest.main(verbosity=2)
