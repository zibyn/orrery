"""Unit checks for the SDK's wire contract, run with plain unittest.

    python -m unittest discover -s sdk/python/tests
"""

from __future__ import annotations

import json
import sys
import unittest
from pathlib import Path

import httpx

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from orrery import (  # noqa: E402
    Egress,
    GPUUsage,
    Orrery,
    OrreryError,
    SandboxBinding,
    SandboxUsage,
    Service,
    ServiceEndpoint,
    VolumeMount,
)


def client(handler) -> Orrery:
    return Orrery("http://api", "tok", transport=httpx.MockTransport(handler))


class ErrorTest(unittest.TestCase):
    def test_problem_json_becomes_orrery_error(self) -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(409, json={"code": "conflict", "detail": "the Sandbox is not ready"})

        with self.assertRaises(OrreryError) as caught:
            client(handler).get_sandbox("sb-1")
        err = caught.exception
        self.assertEqual((err.status, err.code, err.detail), (409, "conflict", "the Sandbox is not ready"))


class SandboxTest(unittest.TestCase):
    def test_wait_for_is_sent_and_polling_stops_at_the_wanted_state(self) -> None:
        states = iter(["pending", "pending", "ready"])
        waited = []

        def handler(request: httpx.Request) -> httpx.Response:
            waited.append(request.url.params.get("wait_for"))
            return httpx.Response(200, json={"id": "sb-1", "state": next(states)})

        sandbox = client(handler).wait_for_sandbox("sb-1", "ready", timeout=10)
        self.assertEqual(sandbox.state, "ready")
        self.assertEqual(waited, ["ready", "ready", "ready"])


    def test_egress_is_sent_and_decoded(self) -> None:
        sent = []

        def handler(request: httpx.Request) -> httpx.Response:
            sent.append(json.loads(request.content))
            return httpx.Response(201, json={
                "id": "sb-1", "state": "pending",
                "egress": {"mode": "allowlist", "allow": ["10.0.0.5/32:443"]},
            })

        sandbox = client(handler).create_sandbox(
            cpu=1, memory=1 << 30, egress={"mode": "allowlist", "allow": ["10.0.0.5/32:443"]})
        self.assertEqual(sent[0]["egress"], {"mode": "allowlist", "allow": ["10.0.0.5/32:443"]})
        self.assertEqual(sandbox.egress, Egress(mode="allowlist", allow=["10.0.0.5/32:443"]))

    def test_volumes_are_sent_and_decoded(self) -> None:
        sent = []

        def handler(request: httpx.Request) -> httpx.Response:
            sent.append(json.loads(request.content))
            return httpx.Response(201, json={
                "id": "sb-1", "state": "pending",
                "volumes": [{"volume": "vol-1", "path": "/data"}],
            })

        sandbox = client(handler).create_sandbox(
            cpu=1, memory=1 << 30, volumes=[{"volume": "datasets", "path": "/data"}])
        self.assertEqual(sent[0]["volumes"], [{"volume": "datasets", "path": "/data"}])
        self.assertEqual(sandbox.volumes, [VolumeMount(volume="vol-1", path="/data")])

    def test_egress_defaults_to_open(self) -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, json={"id": "sb-1", "state": "ready", "egress": {"mode": "open"}})

        self.assertEqual(client(handler).get_sandbox("sb-1").egress, Egress(mode="open"))

    def test_disk_omitted_zero_and_finite_are_distinct(self) -> None:
        for disk, sent, effective in (
            (None, False, None),
            (0, True, 0),
            (4 << 20, True, 4 << 20),
        ):
            with self.subTest(disk=disk):
                bodies = []

                def handler(request: httpx.Request) -> httpx.Response:
                    bodies.append(json.loads(request.content))
                    body = {"id": "sb-1", "state": "pending"}
                    if disk is not None:
                        body["disk"] = disk
                    return httpx.Response(201, json=body)

                kwargs = {} if disk is None else {"disk": disk}
                sandbox = client(handler).create_sandbox(cpu=1, memory=1 << 30, **kwargs)
                self.assertEqual("disk" in bodies[0], sent)
                if sent:
                    self.assertEqual(bodies[0]["disk"], disk)
                self.assertEqual(sandbox.disk, effective)

    def test_template_is_sent_and_decoded(self) -> None:
        sent = []

        def handler(request: httpx.Request) -> httpx.Response:
            sent.append(json.loads(request.content))
            return httpx.Response(201, json={
                "id": "sb-1", "state": "pending",
                "template": "registry.example/templates/x@sha256:abc",
            })

        sandbox = client(handler).create_sandbox(template="tv-1")
        self.assertEqual(sent[0]["template"], "tv-1")
        self.assertEqual(sandbox.template, "registry.example/templates/x@sha256:abc")

    def test_sandbox_diagnostics_and_old_responses(self) -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, json={
                "id": "sb-1", "state": "failed", "cause": "runtime_create_failed",
                "disk": 8 << 20, "stage": "sandbox_create", "reason": "disk_quota_exceeded",
            })

        sandbox = client(handler).get_sandbox("sb-1")
        self.assertEqual((sandbox.disk, sandbox.stage, sandbox.reason),
                         (8 << 20, "sandbox_create", "disk_quota_exceeded"))

        old = client(lambda request: httpx.Response(200, json={"id": "sb-2", "state": "ready"}))
        legacy = old.get_sandbox("sb-2")
        self.assertEqual((legacy.disk, legacy.stage, legacy.reason), (None, None, None))

    def test_usage_keeps_unknown_distinct_from_zero(self) -> None:
        missing = client(lambda request: httpx.Response(200, json={
            "sampled_at": None, "freshness": "unavailable",
            "cpu_cores": None, "memory_bytes": None, "memory_limit_bytes": None,
            "gpus": [], "disk_bytes": None,
            "unavailable": ["cpu", "memory", "memory_limit", "gpu", "disk"],
        })).get_sandbox_usage("sb-1")
        self.assertEqual(missing, SandboxUsage(
            sampled_at=None, freshness="unavailable", cpu_cores=None,
            memory_bytes=None, memory_limit_bytes=None, gpus=[], disk_bytes=None,
            unavailable=["cpu", "memory", "memory_limit", "gpu", "disk"],
        ))
        self.assertIsNone(missing.disk_bytes)

        zero = client(lambda request: httpx.Response(200, json={
            "sampled_at": "2026-01-01T00:00:00Z", "freshness": "fresh",
            "cpu_cores": 0, "memory_bytes": 0, "memory_limit_bytes": 0,
            "gpus": [{"uuid": "GPU-1", "utilization_percent": 0,
                      "memory_used_bytes": 0, "memory_total_bytes": 40 << 30}],
            "disk_bytes": 0, "unavailable": [],
        })).get_sandbox_usage("sb-1")
        self.assertEqual((zero.cpu_cores, zero.memory_bytes, zero.disk_bytes), (0, 0, 0))
        self.assertEqual(zero.freshness, "fresh")
        self.assertEqual(zero.gpus, [GPUUsage(
            uuid="GPU-1", utilization_percent=0,
            memory_used_bytes=0, memory_total_bytes=40 << 30,
        )])

        nulls = client(lambda request: httpx.Response(200, json={
            "sampled_at": None, "freshness": "fresh", "cpu_cores": 0.5,
            "memory_bytes": 1, "memory_limit_bytes": 2,
            "gpus": None, "disk_bytes": 0, "unavailable": None,
        })).get_sandbox_usage("sb-1")
        self.assertEqual((nulls.gpus, nulls.unavailable), ([], []))

    def test_exec_result_exposes_diagnostics(self) -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, json={
                "id": "e-1", "sandbox_id": "sb-1", "argv": ["nope"], "state": "finished",
                "result": {"cause": "start_failed", "stage": "exec_start",
                            "reason": "command_not_found"},
            })

        result = client(handler).get_exec("e-1").result
        self.assertEqual((result.cause, result.stage, result.reason),
                         ("start_failed", "exec_start", "command_not_found"))


class ExecOutputTest(unittest.TestCase):
    def test_follow_output_advances_by_frame_end_and_decodes_base64(self) -> None:
        requested = []

        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.path.endswith("/output"):
                after = int(request.url.params["after"])
                requested.append(after)
                if after == 0:
                    # "hi" ends at 0 + 5 + 2; the invalid byte is one byte at 7.
                    return httpx.Response(200, json=[
                        {"seq": 0, "stream": "stdout", "data": "hi"},
                        {"seq": 7, "stream": "stdout", "data": "/w==", "encoding": "base64"},
                    ])
                return httpx.Response(200, json=[])
            return httpx.Response(200, json={"id": "e-1", "state": "finished",
                                             "result": {"cause": "exited", "exit_code": 7}})

        frames = list(client(handler).follow_output("e-1", after=0))
        self.assertEqual([f.data_bytes for f in frames], [b"hi", b"\xff"])
        self.assertEqual([f.end for f in frames], [7, 13])
        self.assertEqual(requested, [0, 13])


class FilesTest(unittest.TestCase):
    def test_list_and_stat_files_decode_entries(self) -> None:
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen[(request.method, request.url.path)] = request.url.params.get("path")
            if request.url.path.endswith("/files/stat"):
                return httpx.Response(200, json={
                    "path": "src/a.txt", "name": "a.txt", "type": "file", "size": 6,
                    "mode": 420, "mod_time": "2026-10-18T00:00:00Z", "link_target": None,
                })
            return httpx.Response(200, json={"items": [
                {"path": "src/a.txt", "name": "a.txt", "type": "file", "size": 6,
                 "mode": 420, "mod_time": "2026-10-18T00:00:00Z"},
                {"path": "src/link", "name": "link", "type": "symlink", "size": 0,
                 "mode": 511, "link_target": "a.txt"},
            ]})

        c = client(handler)
        entries = c.list_files("sb", "src")
        self.assertEqual(
            [(e.path, e.type, e.size) for e in entries],
            [("src/a.txt", "file", 6), ("src/link", "symlink", 0)],
        )
        self.assertEqual(entries[1].link_target, "a.txt")
        entry = c.stat_file("sb", "src/a.txt")
        self.assertEqual((entry.path, entry.type, entry.size, entry.mode),
                         ("src/a.txt", "file", 6, 420))
        self.assertEqual(seen, {
            ("GET", "/api/v1/sandboxes/sb/files"): "src",
            ("GET", "/api/v1/sandboxes/sb/files/stat"): "src/a.txt",
        })

    def test_content_and_archive_round_trip(self) -> None:
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen[(request.method, request.url.path)] = (
                request.url.params.get("path"), request.headers.get("range"), request.content,
            )
            if request.url.path.endswith("/archive"):
                return httpx.Response(200, content=b"tar-bytes")
            if request.method == "PUT":
                return httpx.Response(204)
            return httpx.Response(206, content=b"sandboxes")

        c = client(handler)
        c.write_file("sb", "src/hello.txt", b"hello sandboxes\n")
        self.assertEqual(c.read_file("sb", "src/hello.txt", offset=6, limit=9), b"sandboxes")
        self.assertEqual(c.download_archive("sb", "tree"), b"tar-bytes")
        c.upload_archive("sb", "unpacked", b"tar-bytes")

        self.assertEqual(seen[("PUT", "/api/v1/sandboxes/sb/files/content")][2], b"hello sandboxes\n")
        self.assertEqual(seen[("GET", "/api/v1/sandboxes/sb/files/content")][1], "bytes=6-14")
        archive_get = seen[("GET", "/api/v1/sandboxes/sb/files/archive")]
        self.assertEqual(archive_get[:2], ("tree", None))
        self.assertEqual(seen[("PUT", "/api/v1/sandboxes/sb/files/archive")][2], b"tar-bytes")


class SecretTest(unittest.TestCase):
    def test_secret_name_is_path_escaped(self) -> None:
        paths = []

        def handler(request: httpx.Request) -> httpx.Response:
            paths.append(request.url.raw_path.decode())
            return httpx.Response(200, json={"name": "A B", "updated_at": "2026-10-18T00:00:00Z"})

        client(handler).put_secret("A B", "value")
        client(handler).delete_secret("A B")
        self.assertEqual(paths, ["/api/v1/secrets/A%20B", "/api/v1/secrets/A%20B"])


class ServiceTest(unittest.TestCase):
    def test_create_sends_fields_and_decodes_endpoints(self) -> None:
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["path"] = request.url.path
            seen["key"] = request.headers.get("Idempotency-Key")
            seen["body"] = json.loads(request.content)
            return httpx.Response(201, json={
                "id": "svc-1", "name": "postgres", "ports": [5432],
                "allowed_consumers": ["sb-2"],
                "endpoints": [{"sandbox_id": "sb-1", "state": "ready",
                               "address": "10.0.0.5", "ready": True}],
            })

        service = client(handler).create_service(
            "postgres", [5432], allowed_consumers=["sb-2"], idempotency_key="k1")

        self.assertEqual(seen["path"], "/api/v1/services")
        self.assertEqual(seen["key"], "k1")
        self.assertEqual(seen["body"], {
            "name": "postgres", "ports": [5432], "allowed_consumers": ["sb-2"]})
        self.assertEqual(service, Service(
            id="svc-1", name="postgres", ports=[5432], allowed_consumers=["sb-2"],
            endpoints=[ServiceEndpoint(sandbox_id="sb-1", state="ready",
                                       address="10.0.0.5", ready=True)],
        ))

    def test_list_services_pages(self) -> None:
        seen = {}

        def handler(request: httpx.Request) -> httpx.Response:
            seen["params"] = dict(request.url.params)
            return httpx.Response(200, json={"items": [
                {"id": "svc-1", "name": "postgres", "ports": [5432],
                 "allowed_consumers": [], "endpoints": []},
            ], "next_cursor": "next"})

        page = client(handler).list_services(limit=20, cursor="abc")

        self.assertEqual(seen["params"], {"limit": "20", "cursor": "abc"})
        self.assertEqual([item.name for item in page.items], ["postgres"])
        self.assertEqual(page.next_cursor, "next")

    def test_endpoint_and_binding_paths(self) -> None:
        seen = []
        service = {"id": "svc-1", "name": "postgres", "ports": [5432],
                   "allowed_consumers": [], "endpoints": []}
        binding = {"sandbox_id": "sb-1", "service_id": "svc-1",
                   "service_name": "postgres", "ports": [5432]}

        def handler(request: httpx.Request) -> httpx.Response:
            seen.append((request.method, request.url.path, request.content))
            if request.method == "GET" and "/bindings" in request.url.path:
                return httpx.Response(200, json={"items": [binding], "next_cursor": None})
            if "/bindings" in request.url.path:
                return httpx.Response(201, json=binding)
            return httpx.Response(200, json=service)

        c = client(handler)
        c.add_service_endpoint("svc-1", "sb-1")
        c.set_service_endpoint_ready("svc-1", "sb-1", True)
        c.remove_service_endpoint("svc-1", "sb-1")
        created = c.create_sandbox_binding("sb-1", "svc-1")
        c.list_sandbox_bindings("sb-1")
        c.delete_sandbox_binding("sb-1", "svc-1")

        self.assertEqual(seen[0], ("POST", "/api/v1/services/svc-1/endpoints",
                                   b'{"sandbox_id":"sb-1"}'))
        self.assertEqual(seen[1], ("PATCH", "/api/v1/services/svc-1/endpoints/sb-1",
                                   b'{"ready":true}'))
        self.assertEqual(seen[2], ("DELETE", "/api/v1/services/svc-1/endpoints/sb-1", b""))
        self.assertEqual(seen[3], ("POST", "/api/v1/sandboxes/sb-1/bindings",
                                   b'{"service":"svc-1"}'))
        self.assertEqual(seen[4][:2], ("GET", "/api/v1/sandboxes/sb-1/bindings"))
        self.assertEqual(seen[5], ("DELETE", "/api/v1/sandboxes/sb-1/bindings/svc-1", b""))
        self.assertEqual(created, SandboxBinding(
            sandbox_id="sb-1", service_id="svc-1", service_name="postgres", ports=[5432]))

    def test_service_errors_map_to_orrery_error(self) -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(404, json={"code": "not_found", "detail": "no such Service"})

        with self.assertRaises(OrreryError) as caught:
            client(handler).get_service("missing")
        self.assertEqual((caught.exception.status, caught.exception.code),
                         (404, "not_found"))


if __name__ == "__main__":
    unittest.main()
