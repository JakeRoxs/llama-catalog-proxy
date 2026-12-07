#!/usr/bin/env python3
"""Example lifecycle helper for an existing ComfyUI container."""

import argparse
import http.client
import json
import os
import queue
import signal
import struct
import sys
import threading
import time
import urllib.parse
from collections.abc import Mapping
from pathlib import Path
from typing import Literal, TypedDict, cast


POLL_INTERVAL = 2
MAX_COMFYUI_RESPONSE_BYTES = 1 << 20
DEFAULT_COMFYUI_UNLOAD_TIMEOUT = 8


class ContainerState(TypedDict):
    Running: bool


class ContainerDetails(TypedDict):
    State: ContainerState
    Config: dict[str, object]


def required_env(name: str) -> str:
    value = os.environ.get(name, "").strip()
    if not value:
        raise ValueError(f"Set {name} before running this command")
    return value


def docker_connection(timeout: float = 35) -> http.client.HTTPConnection:
    host = required_env("DOCKER_API_HOST")
    raw_port = required_env("DOCKER_API_PORT")
    try:
        port = int(raw_port)
    except ValueError:
        port = 0
    if not 1 <= port <= 65535:
        raise ValueError("DOCKER_API_PORT must be an integer from 1 to 65535")
    return http.client.HTTPConnection(host, port, timeout=timeout)


def request(
    method: str, path: str, expected: set[int], timeout: float = 35
) -> bytes:
    connection = docker_connection(timeout)
    try:
        connection.request(method, path)
        response = connection.getresponse()
        if response.status not in expected:
            raise RuntimeError(
                f"Docker API {method} {path} returned HTTP {response.status}"
            )
        return response.read()
    finally:
        connection.close()


def inspect(name: str) -> ContainerState:
    encoded = urllib.parse.quote(name, safe="")
    body = request("GET", f"/containers/{encoded}/json", {200})
    details = cast(ContainerDetails, json.loads(body))
    return details["State"]


def stop(name: str, timeout: int = 30) -> None:
    if timeout < 0:
        raise ValueError("stop timeout must be non-negative")
    encoded = urllib.parse.quote(name, safe="")
    _ = request(
        "POST", f"/containers/{encoded}/stop?t={timeout}", {204, 304},
        timeout=timeout + 5,
    )


def comfyui_request(
    method: str,
    path: str,
    expected: set[int],
    timeout: float,
    api_url: str,
    body: bytes | None = None,
) -> bytes:
    parsed_api_url = urllib.parse.urlsplit(api_url)
    if (
        parsed_api_url.scheme not in {"http", "https"}
        or not parsed_api_url.hostname
        or parsed_api_url.username is not None
        or parsed_api_url.password is not None
        or parsed_api_url.path not in {"", "/"}
        or parsed_api_url.query
        or parsed_api_url.fragment
    ):
        raise ValueError(
            "COMFYUI_API_URL must be an HTTP(S) origin without credentials or path"
        )

    connection_type = (
        http.client.HTTPSConnection
        if parsed_api_url.scheme == "https"
        else http.client.HTTPConnection
    )
    connection = connection_type(
        parsed_api_url.hostname, parsed_api_url.port, timeout=timeout
    )
    headers = {"Accept": "application/json"}
    if body is not None:
        headers["Content-Type"] = "application/json"
    api_key = os.environ.get("COMFYUI_API_KEY")
    if api_key:
        if parsed_api_url.scheme != "https":
            raise ValueError("COMFYUI_API_KEY requires an HTTPS origin")
        if not all("!" <= char <= "~" for char in api_key):
            raise ValueError("COMFYUI_API_KEY must contain only visible ASCII characters")
        header = os.environ.get("COMFYUI_API_KEY_HEADER", "Authorization")
        if header == "Authorization":
            headers[header] = f"Bearer {api_key}"
        elif header == "X-API-Key":
            headers[header] = api_key
        else:
            raise ValueError("COMFYUI_API_KEY_HEADER must be Authorization or X-API-Key")
    try:
        connection.request(method, path, body=body, headers=headers)
        response = connection.getresponse()
        if response.status not in expected:
            raise RuntimeError(f"ComfyUI {method} {path} returned HTTP {response.status}")
        response_body = response.read(MAX_COMFYUI_RESPONSE_BYTES + 1)
        if len(response_body) > MAX_COMFYUI_RESPONSE_BYTES:
            raise RuntimeError(f"ComfyUI {method} {path} response exceeded size limit")
        return response_body
    finally:
        connection.close()


def comfyui_queue_busy(timeout: float, api_url: str) -> bool:
    body = comfyui_request("GET", "/queue", {200}, timeout, api_url)
    try:
        payload = cast(object, json.loads(body))
    except json.JSONDecodeError as error:
        raise RuntimeError("ComfyUI /queue returned invalid JSON") from error
    if not isinstance(payload, Mapping):
        raise RuntimeError("ComfyUI /queue response must be an object")
    payload = cast(Mapping[str, object], payload)
    running = payload.get("queue_running")
    pending = payload.get("queue_pending")
    if not isinstance(running, list) or not isinstance(pending, list):
        raise RuntimeError("ComfyUI /queue response lacks running/pending job lists")
    running = cast(list[object], running)
    pending = cast(list[object], pending)
    return bool(running or pending)


def unload_comfyui(
    timeout: int = DEFAULT_COMFYUI_UNLOAD_TIMEOUT,
    poll_interval: float = 1,
    *,
    minimum_free_vram: int | None = None,
    gpu_index: int | None = None,
) -> None:
    """Request model and memory release without stopping ComfyUI."""
    if timeout <= 0 or poll_interval <= 0:
        raise ValueError("unload timeout and poll interval must be positive")
    if minimum_free_vram is not None and minimum_free_vram <= 0:
        raise ValueError("minimum free VRAM must be positive")
    if gpu_index is not None and (gpu_index < 0 or minimum_free_vram is None):
        raise ValueError("--gpu-index requires a non-negative index and a VRAM threshold")

    api_url = required_env("COMFYUI_API_URL")
    deadline = time.monotonic() + timeout
    wait_for_empty_comfyui_queue(deadline, api_url, poll_interval)

    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise TimeoutError("ComfyUI unload timed out before /free")
    body = json.dumps({"unload_models": True, "free_memory": True}).encode("utf-8")
    # /free is asynchronous; a successful response does not prove VRAM was released.
    _ = comfyui_request(
        "POST", "/free", {200, 202, 204}, min(remaining, 5), api_url, body
    )
    if minimum_free_vram is not None:
        verify_comfyui_release(deadline, api_url, poll_interval, minimum_free_vram, gpu_index)


def wait_for_empty_comfyui_queue(
    deadline: float, api_url: str, poll_interval: float
) -> None:
    empty_samples = 0
    while empty_samples < 2:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError(
                "ComfyUI queue did not become stably empty before unload timeout"
            )
        if comfyui_queue_busy(min(remaining, 5), api_url):
            empty_samples = 0
        else:
            empty_samples += 1
        if empty_samples < 2:
            time.sleep(min(poll_interval, max(0, deadline - time.monotonic())))


def comfyui_gpu_free_bytes(body: bytes, gpu_index: int | None) -> int:
    try:
        stats = cast(object, json.loads(body))
    except json.JSONDecodeError as error:
        raise RuntimeError("ComfyUI /system_stats returned invalid JSON") from error
    raw_devices = (
        cast(Mapping[str, object], stats).get("devices")
        if isinstance(stats, Mapping) else None
    )
    if not isinstance(raw_devices, list) or not all(
        isinstance(device, Mapping) for device in cast(list[object], raw_devices)
    ):
        raise RuntimeError("ComfyUI /system_stats lacks valid device statistics")
    devices = cast(list[Mapping[str, object]], raw_devices)
    candidates = [
        device for device in devices
        if isinstance(device.get("type"), str) and device["type"] != "cpu"
        and (gpu_index is None or (
            type(device.get("index")) is int and device["index"] == gpu_index
        ))
    ]
    if len(candidates) != 1:
        raise RuntimeError(
            "Expected one matching GPU in ComfyUI /system_stats; use --gpu-index when multiple GPUs are reported"
        )
    free = candidates[0].get("vram_free")
    total = candidates[0].get("vram_total")
    if type(free) is not int or type(total) is not int or not 0 <= free <= total or total <= 0:
        raise RuntimeError("invalid ComfyUI VRAM statistics")
    return free


def verify_comfyui_release(
    deadline: float,
    api_url: str,
    poll_interval: float,
    minimum_free_vram: int,
    gpu_index: int | None,
) -> None:
    samples = 0
    while samples < 2 and (remaining := deadline - time.monotonic()) > 0:
        if comfyui_queue_busy(min(remaining, 5), api_url):
            samples = 0
        else:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                break
            body = comfyui_request("GET", "/system_stats", {200}, min(remaining, 5), api_url)
            free = comfyui_gpu_free_bytes(body, gpu_index)
            samples = samples + 1 if free >= minimum_free_vram else 0
        if samples < 2:
            time.sleep(min(poll_interval, max(0, deadline - time.monotonic())))
    if samples < 2 or time.monotonic() >= deadline:
        raise TimeoutError("ComfyUI did not report enough free VRAM before unload timeout")


def unload_watcher(
    name: str, pid: int, minimum_free_vram: int, timeout: int, gpu_index: int | None
) -> None:
    """Verify release before ending a sibling watcher, not the container."""
    if not hasattr(os, "pidfd_open") or not hasattr(signal, "pidfd_send_signal"):
        raise RuntimeError("unload-watcher requires Linux with pidfd support")
    if pid <= 1 or pid == os.getpid():
        raise ValueError("expected a sibling watcher PID")

    # Pin the process so PID reuse cannot redirect SIGTERM.
    fd = os.pidfd_open(pid)
    try:
        proc = Path(f"/proc/{pid}")
        argv = (proc / "cmdline").read_bytes().rstrip(b"\0").split(b"\0")
        if (
            len(argv) != 4
            or argv[2:] != [b"start", os.fsencode(name)]
            or not os.path.isabs(argv[1])
            or os.path.realpath(os.fsdecode(argv[1])) != os.path.realpath(__file__)
        ):
            raise ValueError("PID does not identify this helper watching that container")
        parent = next(
            (line.split()[1] for line in (proc / "status").read_text().splitlines()
             if line.startswith("PPid:")),
            None,
        )
        if parent is None or int(parent) != os.getppid():
            raise ValueError("the watcher and unload-watcher must have the same launcher")
        signal.pidfd_send_signal(fd, 0)
        unload_comfyui(timeout, minimum_free_vram=minimum_free_vram, gpu_index=gpu_index)
        try:
            signal.pidfd_send_signal(fd, signal.SIGTERM)
        except ProcessLookupError:
            pass  # The watcher exited on its own during unload.
    finally:
        os.close(fd)


def read_exact(stream: http.client.HTTPResponse, size: int) -> bytes:
    data = bytearray()
    while len(data) < size:
        chunk = stream.read(size - len(data))
        if not chunk:
            raise EOFError("Docker log stream ended unexpectedly")
        data.extend(chunk)
    return bytes(data)


def _follow_tty_logs(response: http.client.HTTPResponse) -> None:
    while True:
        chunk = response.read1(65536)
        if not chunk:
            return
        sys.stdout.buffer.write(chunk)  # pyright: ignore[reportUnusedCallResult]
        sys.stdout.buffer.flush()  # pyright: ignore[reportUnusedCallResult]


def _follow_multiplexed_logs(response: http.client.HTTPResponse) -> None:
    while True:
        header = response.read(1)
        if not header:
            return
        header += read_exact(response, 7)
        stream_id, length = struct.unpack(">B3xI", header)
        if stream_id not in (1, 2):
            raise RuntimeError(f"Unexpected Docker log stream ID: {stream_id}")

        output = sys.stderr.buffer if stream_id == 2 else sys.stdout.buffer
        remaining = length
        while remaining:
            chunk = read_exact(response, min(remaining, 65536))
            output.write(chunk)  # pyright: ignore[reportUnusedCallResult]
            output.flush()  # pyright: ignore[reportUnusedCallResult]
            remaining -= len(chunk)


def follow_logs(name: str, since: int, errors: queue.Queue[Exception]) -> None:
    connection: http.client.HTTPConnection | None = None
    try:
        encoded = urllib.parse.quote(name, safe="")
        details = cast(
            ContainerDetails,
            json.loads(request("GET", f"/containers/{encoded}/json", {200})),
        )
        tty = details["Config"].get("Tty") is True

        query = urllib.parse.urlencode(
            {
                "follow": "true",
                "stdout": "true",
                "stderr": "true",
                "since": str(since),
            }
        )

        connection = docker_connection()
        connection.request("GET", f"/containers/{encoded}/logs?{query}")
        response = connection.getresponse()
        if response.status != 200:
            raise RuntimeError(
                f"Docker logs for {name} returned HTTP {response.status}"
            )

        # Idle containers may emit no logs for long periods.
        if connection.sock is not None:
            _ = connection.sock.settimeout(None)

        if tty:
            # TTY containers expose a single, unframed stream.
            _follow_tty_logs(response)
        else:
            # Non-TTY Docker logs have an 8-byte header per frame.
            _follow_multiplexed_logs(response)
    except Exception as error:
        errors.put(error)
    finally:
        if connection is not None:
            connection.close()


def _check_follower(
    name: str, follower: threading.Thread, errors: queue.Queue[Exception]
) -> None:
    try:
        log_error = errors.get_nowait()
    except queue.Empty:
        if not follower.is_alive():
            raise RuntimeError(
                f"Log stream for {name} ended while container is running"
            )
        return
    raise RuntimeError(
        f"Failed to follow logs for {name}: {log_error}"
    ) from log_error


def start(name: str) -> None:
    encoded = urllib.parse.quote(name, safe="")

    # Include startup messages without replaying the entire retained history.
    since = int(time.time())
    _ = request("POST", f"/containers/{encoded}/start", {204, 304})

    inspect_backoff = POLL_INTERVAL
    log_backoff = POLL_INTERVAL
    follower: threading.Thread | None = None
    errors: queue.Queue[Exception] | None = None
    while True:
        try:
            state = inspect(name)
        except Exception as error:
            print(
                f"Unable to inspect persistent container {name} ({type(error).__name__}); retrying",
                file=sys.stderr,
                flush=True,
            )
            time.sleep(inspect_backoff)
            inspect_backoff = min(inspect_backoff * 2, 30)
            continue

        inspect_backoff = POLL_INTERVAL
        if not state["Running"]:
            if follower is not None:
                follower.join(timeout=5)
            return

        if follower is None or errors is None:
            errors = queue.Queue()
            follower = threading.Thread(
                target=follow_logs,
                args=(name, since, errors),
                daemon=True,
            )
            follower.start()

        try:
            _check_follower(name, follower, errors)
        except Exception as error:
            print(
                f"Docker log stream for persistent container {name} disconnected ({type(error).__name__}); reconnecting",
                file=sys.stderr,
                flush=True,
            )
            follower.join(timeout=1)
            time.sleep(log_backoff)
            log_backoff = min(log_backoff * 2, 30)
            # Reconnect from a short overlap so lines around the disconnect are
            # not silently lost. Duplicate log lines are preferable to stopping
            # the persistent server when an idle log stream is closed.
            since = max(0, int(time.time()) - 2)
            follower = None
            errors = None
            continue

        log_backoff = POLL_INTERVAL
        time.sleep(POLL_INTERVAL)


class StartArgs(TypedDict):
    command: Literal["start"]
    container: str


class TimedArgs(TypedDict):
    timeout: int | None
    timeout_seconds: int | None


class StopArgs(TimedArgs):
    command: Literal["stop"]
    container: str


class UnloadArgs(TimedArgs):
    command: Literal["unload"]
    min_free_vram_bytes: int | None
    gpu_index: int | None


class UnloadWatcherArgs(TimedArgs):
    command: Literal["unload-watcher"]
    container: str
    pid: int
    min_free_vram_bytes: int
    gpu_index: int | None


def add_timeout_option(parser: argparse.ArgumentParser, help_text: str) -> None:
    _ = parser.add_argument("timeout_seconds", metavar="TIMEOUT", type=int, nargs="?")
    _ = parser.add_argument("--timeout", metavar="SECONDS", type=int, help=help_text)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    start_parser = commands.add_parser("start", help="start a container and follow its logs")
    _ = start_parser.add_argument("container")
    stop_parser = commands.add_parser("stop", help="stop a container")
    _ = stop_parser.add_argument("container")
    add_timeout_option(stop_parser, "Docker stop grace period in seconds")
    unload_parser = commands.add_parser(
        "unload", help="request model unload without stopping ComfyUI"
    )
    _ = unload_parser.add_argument(
        "container", nargs="?",
        help="legacy argument; COMFYUI_API_URL selects the target",
    )
    _ = unload_parser.add_argument("--min-free-vram-bytes", type=int)
    watcher_parser = commands.add_parser(
        "unload-watcher", help="verify free VRAM before ending a sibling watcher"
    )
    _ = watcher_parser.add_argument("container")
    _ = watcher_parser.add_argument("pid", type=int)
    _ = watcher_parser.add_argument("min_free_vram_bytes", type=int)
    for unload_command in (unload_parser, watcher_parser):
        add_timeout_option(
            unload_command, "time budget in seconds for queue, unload, and optional VRAM checks"
        )
        _ = unload_command.add_argument(
            "--gpu-index", type=int, help="device index reported by ComfyUI /system_stats"
        )
    # The required subcommand and its argument declarations determine this shape.
    parsed_args = cast(object, vars(parser.parse_args()))
    args = cast(StartArgs | StopArgs | UnloadArgs | UnloadWatcherArgs, parsed_args)
    if args["command"] == "start":
        start(args["container"])
        return

    if args["timeout"] is not None and args["timeout_seconds"] is not None:
        parser.error("specify TIMEOUT or --timeout, not both")
    timeout = args["timeout"] if args["timeout"] is not None else args["timeout_seconds"]
    if timeout is None:
        timeout = 30 if args["command"] == "stop" else DEFAULT_COMFYUI_UNLOAD_TIMEOUT

    if args["command"] == "unload":
        unload_comfyui(
            timeout, minimum_free_vram=args["min_free_vram_bytes"], gpu_index=args["gpu_index"]
        )
    elif args["command"] == "unload-watcher":
        unload_watcher(
            args["container"], args["pid"], args["min_free_vram_bytes"], timeout, args["gpu_index"]
        )
    else:
        stop(args["container"], timeout)


if __name__ == "__main__":
    try:
        main()
    except Exception as error:
        print(error, file=sys.stderr, flush=True)
        raise SystemExit(1)
