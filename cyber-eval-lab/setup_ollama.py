#!/usr/bin/env python3
"""
setup_ollama.py - step-by-step Ollama setup for llm_cyber_eval_demo.py
======================================================================
Gets a small, CPU-friendly local model ready in five visible steps. It uses
only the Python standard library and runs on Linux, macOS and Windows.

    Step 1  Find Ollama (and help you install it if it is missing)
    Step 2  Make sure the Ollama server is running
    Step 3  Download the model
    Step 4  Install the official Python client into ./.venv   (optional)
    Step 5  Smoke-test the model and measure its speed

USAGE  (on Windows type `python` or `py` instead of `python3`)
    python3 setup_ollama.py                        # default: qwen2.5:1.5b (~1 GB)
    python3 setup_ollama.py --model qwen2.5:0.5b   # tiniest option (~400 MB)
    python3 setup_ollama.py --yes                  # answer "yes" to the questions
    python3 setup_ollama.py --no-python-client     # skip step 4

Running it again is safe: finished steps are detected and skipped.

WHAT IT CHANGES ON YOUR MACHINE
    - Linux only: can run Ollama's official installer (asks first, needs sudo).
    - May start `ollama serve` in the background, reachable from this machine
      only, and writes its log to ollama-serve.log next to this file.
    - Downloads the model into Ollama's model folder.
    - Creates a .venv folder next to this file for the Python client.
"""

from __future__ import annotations

import argparse
import importlib.util
import json
import os
import platform
import shutil
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

DEFAULT_MODEL = "qwen2.5:1.5b"
# 127.0.0.1, not "localhost": Ollama listens on IPv4, and "localhost" may try IPv6 first.
DEFAULT_HOST = os.environ.get("OLLAMA_HOST") or "http://127.0.0.1:11434"
HERE = Path(__file__).resolve().parent
DEMO_SCRIPT = HERE / "llm_cyber_eval_demo.py"
SERVER_LOG = HERE / "ollama-serve.log"
DOWNLOAD_PAGE = "https://ollama.com/download"
# Ollama's official Linux installer. A fixed string with no user input in it,
# which is why handing it to a shell is fine here (compare demo 2!).
LINUX_INSTALL = "curl -fsSL https://ollama.com/install.sh | sh"

# CPU-friendly server settings. They are applied only when THIS script starts the
# server, and anything you have already exported in your shell wins.
CPU_FRIENDLY_SETTINGS = {
    "OLLAMA_NUM_PARALLEL": "1",       # answer one request at a time
    "OLLAMA_MAX_LOADED_MODELS": "1",  # keep a single model in RAM
    "OLLAMA_KEEP_ALIVE": "10m",       # stay loaded between runs (loading is the slow part)
}
KNOWN_SIZES = {"qwen2.5:1.5b": "about 1 GB", "qwen2.5:0.5b": "about 400 MB"}
NUM_CTX = 2048           # same small context window the demo asks for
DEMO_TOKENS = 900        # rough size of one default demo run, for the time estimate
TOTAL_STEPS = 5


class SetupError(Exception):
    """A problem this script cannot fix by itself. The message says what to do."""


def step(number: int, title: str) -> None:
    print(f"\n[{number}/{TOTAL_STEPS}] {title}")


def info(message: str) -> None:
    for line in message.splitlines():
        print("      " + line)


def confirm(question: str, assume_yes: bool) -> bool:
    if assume_yes:
        info(f"{question} yes (--yes)")
        return True
    if not sys.stdin.isatty():  # nobody to ask, so the safe answer is "no"
        return False
    return input(f"      {question} [y/N] ").strip().lower() in ("y", "yes")


def pretty(path) -> str:
    """A path as you would type it: relative when possible, quoted if it has spaces."""
    path = Path(path)
    try:
        path = path.relative_to(Path.cwd())
    except ValueError:
        pass
    text = str(path)
    return f'"{text}"' if " " in text else text


# ---------------------------------------------------------------------------
# Talking to the Ollama REST API (standard library only)
# ---------------------------------------------------------------------------
def normalise_host(raw: str) -> str:
    """Turn 'localhost', '127.0.0.1:11434' or a full URL into a clean base URL."""
    host = raw.strip().rstrip("/")
    if "://" not in host:
        if host.startswith(":"):
            host = "127.0.0.1" + host
        if ":" not in host:
            host += ":11434"
        host = "http://" + host
    return host.replace("//0.0.0.0", "//127.0.0.1")  # 0.0.0.0 is a listen address


def is_this_machine(host: str) -> bool:
    return urllib.parse.urlsplit(host).hostname in ("localhost", "127.0.0.1", "::1")


def api(host: str, path: str, payload=None, timeout: float = 10):
    """Call one REST endpoint and return the open HTTP response."""
    # Requests to this machine must never be sent through a system/corporate proxy.
    handlers = [urllib.request.ProxyHandler({})] if is_this_machine(host) else []
    opener = urllib.request.build_opener(*handlers)
    body = None if payload is None else json.dumps(payload).encode("utf-8")
    request = urllib.request.Request(host + path, data=body,
                                     headers={"Content-Type": "application/json"})
    return opener.open(request, timeout=timeout)


def error_text(exc: Exception) -> str:
    """Ollama puts the reason for a failed request in a JSON field called 'error'."""
    if isinstance(exc, urllib.error.HTTPError):
        try:
            return str(json.load(exc).get("error") or exc)
        except Exception:
            pass
    return str(exc)


def server_version(host: str) -> str | None:
    """The server's version string, or None when nothing answers at `host`."""
    try:
        with api(host, "/api/version", timeout=3) as response:
            return str(json.load(response).get("version", "unknown"))
    except urllib.error.HTTPError:
        return "unknown"  # something answered, it just does not know this route
    except (OSError, ValueError):
        return None


def wait_for_server(host: str, seconds: float, process=None) -> bool:
    deadline = time.time() + seconds
    while time.time() < deadline:
        if server_version(host):
            return True
        if process is not None and process.poll() is not None:
            return False  # the server we started has already exited
        time.sleep(0.5)
    return False


def canonical(name: str) -> str:
    """Ollama treats 'phi3' and 'phi3:latest' as the same model."""
    return name if ":" in name else name + ":latest"


def installed_models(host: str) -> list[str]:
    with api(host, "/api/tags") as response:
        models = json.load(response).get("models", [])
    return [m.get("model") or m.get("name") or "" for m in models]


# ---------------------------------------------------------------------------
# Step 1 - find or install Ollama
# ---------------------------------------------------------------------------
def find_ollama() -> str | None:
    """Path of the `ollama` program, looking in PATH and the usual install folders."""
    found = shutil.which("ollama")
    if found:
        return found
    system = platform.system()
    if system == "Windows":
        usual = [Path(os.environ.get("LOCALAPPDATA", "")) / "Programs" / "Ollama" / "ollama.exe"]
    elif system == "Darwin":
        usual = [Path("/Applications/Ollama.app/Contents/Resources/ollama"),
                 Path("/usr/local/bin/ollama"), Path("/opt/homebrew/bin/ollama")]
    else:
        usual = [Path("/usr/local/bin/ollama"), Path("/usr/bin/ollama")]
    for candidate in usual:
        if candidate.is_file():
            return str(candidate)
    return None


def install_ollama(assume_yes: bool) -> str:
    """Install Ollama (Linux) or explain how to (macOS, Windows). Returns the program path."""
    system = platform.system()
    if system == "Darwin":
        raise SetupError("Ollama is not installed yet.\n"
                         f"  1. Download the macOS app from {DOWNLOAD_PAGE}\n"
                         "  2. Drag it into Applications and open it once\n"
                         "  3. Run this script again")
    if system == "Windows":
        raise SetupError("Ollama is not installed yet.\n"
                         f"  1. Download and run OllamaSetup.exe from {DOWNLOAD_PAGE}\n"
                         "  2. Open a NEW terminal window (so it can find `ollama`)\n"
                         "  3. Run this script again")

    info("Ollama is not installed yet. Its official installer for Linux is:")
    info(f"    {LINUX_INSTALL}")
    if shutil.which("curl") is None:
        raise SetupError("The installer needs `curl`. Install curl with your package manager "
                         "(for example: sudo apt install curl), then run this script again.")
    if not confirm("Run it now? It will ask for your sudo password.", assume_yes):
        raise SetupError("Run the installer command above yourself, then run this script again.")
    if subprocess.run(["sh", "-c", LINUX_INSTALL]).returncode != 0:
        raise SetupError("The installer reported a problem (see its messages above).")
    binary = find_ollama()
    if binary is None:
        raise SetupError("The installer finished, but `ollama` is still not on your PATH. "
                         "Open a new terminal and run this script again.")
    info(f"Installed: {binary}")
    return binary


# ---------------------------------------------------------------------------
# Step 2 - make sure the server is running
# ---------------------------------------------------------------------------
def has_system_service() -> bool:
    """True on Linux when Ollama is installed as a systemd service."""
    if platform.system() != "Linux" or shutil.which("systemctl") is None:
        return False
    return subprocess.run(["systemctl", "cat", "ollama.service"],
                          capture_output=True).returncode == 0


def start_server(binary: str, host: str, assume_yes: bool):
    """Start the server and wait until it answers. Returns our background process, if any."""
    if has_system_service():
        info("Ollama is installed as a system service, but the service is not running.")
        if confirm("Start it with `sudo systemctl start ollama`?", assume_yes):
            subprocess.run(["sudo", "systemctl", "start", "ollama"])
            if wait_for_server(host, 20):
                info("The system service is running.")
                return None
            info("The service did not come up.")
        info("Using a private server instead. Note that it keeps its own model folder")
        info("(~/.ollama), separate from the system service's.")

    env = dict(os.environ)
    for name, value in CPU_FRIENDLY_SETTINGS.items():
        env.setdefault(name, value)
    port = urllib.parse.urlsplit(host).port or 11434
    env["OLLAMA_HOST"] = f"127.0.0.1:{port}"  # listen on this machine only
    options = {"stdin": subprocess.DEVNULL, "stderr": subprocess.STDOUT, "env": env}
    if os.name == "nt":
        options["creationflags"] = (getattr(subprocess, "DETACHED_PROCESS", 0)
                                    | getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0))
    else:
        options["start_new_session"] = True  # keep running after this script exits

    info(f"Starting `{pretty(binary)} serve` in the background with CPU-friendly settings:")
    info("    " + "  ".join(f"{name}={env[name]}" for name in CPU_FRIENDLY_SETTINGS))
    with open(SERVER_LOG, "ab") as log:
        process = subprocess.Popen([binary, "serve"], stdout=log, **options)
    if not wait_for_server(host, 60, process):
        tail = SERVER_LOG.read_text(errors="replace").strip().splitlines()[-8:]
        raise SetupError("The server did not start. Last lines of its log "
                         f"({pretty(SERVER_LOG)}):\n  " + "\n  ".join(tail or ["(log is empty)"]))
    info(f"Server is up (process {process.pid}, log: {pretty(SERVER_LOG)}).")
    return process


# ---------------------------------------------------------------------------
# Step 3 - download the model
# ---------------------------------------------------------------------------
def pull_model(host: str, model: str) -> None:
    """POST /api/pull streams one JSON progress object per line until 'success'."""
    interactive, last_label, success = sys.stdout.isatty(), None, False
    try:
        with api(host, "/api/pull", {"model": model, "stream": True}, timeout=300) as response:
            for line in response:
                if not line.strip():
                    continue
                event = json.loads(line)
                if "error" in event:
                    raise SetupError(f"Ollama could not download '{model}': {event['error']}\n"
                                     "  Check the model name at https://ollama.com/library")
                status = event.get("status", "")
                total, completed = event.get("total"), event.get("completed")
                text = status
                if total and completed is not None:
                    text = f"{status}  {completed / total:4.0%} of {total / 1e6:,.0f} MB"
                if interactive:
                    print("\r      " + text.ljust(70), end="", flush=True)
                elif status != last_label:
                    info(status)
                last_label = status
                success = status == "success"
    except (OSError, ValueError) as exc:
        raise SetupError(f"The download failed: {error_text(exc)}\n"
                         "  Check your internet connection and run this script again; "
                         "Ollama picks up where it stopped.") from exc
    finally:
        if interactive:
            print()
    if not success:
        raise SetupError("The download ended early. Run this script again to continue it.")


# ---------------------------------------------------------------------------
# Step 4 - the official Python client (optional)
# ---------------------------------------------------------------------------
def install_python_client() -> str:
    """Make `import ollama` work. Returns the Python program to run the demo with."""
    if importlib.util.find_spec("ollama") is not None:
        info("The `ollama` package is already installed for this Python.")
        return sys.executable

    python = Path(sys.executable)
    if sys.prefix == sys.base_prefix:  # not inside a virtual environment: make our own
        venv = HERE / ".venv"
        python = venv / ("Scripts/python.exe" if os.name == "nt" else "bin/python")
        if not python.exists():
            existed = venv.exists()
            info(f"Creating a virtual environment in {pretty(venv)}")
            made = subprocess.run([sys.executable, "-m", "venv", str(venv)],
                                  capture_output=True, text=True)
            if made.returncode != 0 or not python.exists():
                if not existed:
                    shutil.rmtree(venv, ignore_errors=True)  # remove our half-made folder
                info("Could not create it, so this step is skipped. That is fine: the demo")
                info("falls back to plain HTTP. To fix it later on Debian/Ubuntu:")
                info("    sudo apt install python3-venv")
                return sys.executable

    if subprocess.run([str(python), "-c", "import ollama"], capture_output=True).returncode == 0:
        info(f"Already installed. Python to use: {pretty(python)}")
        return str(python)
    info("Installing the `ollama` package with pip...")
    done = subprocess.run([str(python), "-m", "pip", "install", "--quiet",
                           "--disable-pip-version-check", "ollama"],
                          capture_output=True, text=True)
    if done.returncode != 0:
        reason = (done.stderr.strip().splitlines() or ["unknown pip error"])[-1]
        info(f"pip could not install it ({reason}).")
        info("Skipping this step. That is fine: the demo falls back to plain HTTP.")
        return sys.executable
    info(f"Installed. Python to use: {pretty(python)}")
    return str(python)


# ---------------------------------------------------------------------------
# Step 5 - smoke test
# ---------------------------------------------------------------------------
def smoke_test(host: str, model: str) -> None:
    payload = {
        "model": model,
        "stream": False,
        "messages": [{"role": "user", "content": "Count from 1 to 20, separated by spaces."}],
        "options": {"temperature": 0, "num_predict": 48, "num_ctx": NUM_CTX},
    }
    info("Asking the model to count to 20 (the first answer includes loading the model)...")
    started = time.time()
    try:
        with api(host, "/api/chat", payload, timeout=600) as response:
            data = json.load(response)
    except (OSError, ValueError) as exc:
        raise SetupError(f"The test request failed: {error_text(exc)}\n"
                         "  If this mentions memory, try the smaller model:\n"
                         f"      {pretty(sys.executable)} {pretty(Path(__file__))} "
                         "--model qwen2.5:0.5b") from exc
    seconds = time.time() - started
    answer = " ".join((data.get("message") or {}).get("content", "").split())
    if not answer:
        raise SetupError("The model returned an empty answer. Try again, or pick another model.")
    info(f"Model answered in {seconds:.1f}s: {answer[:60]}")

    tokens, nanoseconds = data.get("eval_count") or 0, data.get("eval_duration") or 0
    if tokens and nanoseconds:
        speed = tokens / (nanoseconds / 1e9)  # Ollama reports durations in nanoseconds
        minutes = max(1, round(DEMO_TOKENS / speed / 60))
        info(f"Speed: about {speed:.0f} tokens per second on this machine.")
        info(f"A default demo run should take roughly {minutes} minute(s).")


# ---------------------------------------------------------------------------
def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Step-by-step Ollama setup for llm_cyber_eval_demo.py")
    parser.add_argument("--model", default=DEFAULT_MODEL,
                        help=f"model to download (default: {DEFAULT_MODEL})")
    parser.add_argument("--host", default=DEFAULT_HOST,
                        help="Ollama server address (default: $OLLAMA_HOST or 127.0.0.1:11434)")
    parser.add_argument("--yes", action="store_true",
                        help='answer "yes" to questions (install Ollama, start the service)')
    parser.add_argument("--no-python-client", action="store_true",
                        help="skip step 4 (the demo then uses plain HTTP)")
    return parser.parse_args()


def run(args: argparse.Namespace) -> None:
    host = normalise_host(args.host)
    local = is_this_machine(host)
    print(f"Setting up Ollama with the model '{args.model}' at {host}")

    step(1, "Find Ollama")
    version, binary = server_version(host), find_ollama()
    if version:
        info(f"A server is already answering (version {version}).")
    elif binary:
        info(f"Found the program: {binary}")
    elif not local:
        raise SetupError(f"Nothing answers at {host}, and that is another machine, "
                         "so it has to be started there.")
    else:
        binary = install_ollama(args.yes)
        wait_for_server(host, 5)  # the Linux installer usually starts a service itself

    step(2, "Make sure the Ollama server is running")
    started_by_us = None
    if server_version(host):
        info("It is running. Its settings are left untouched.")
    elif not local or binary is None:
        raise SetupError(f"Nothing answers at {host} any more. Start Ollama, then run this "
                         "script again.")
    else:
        started_by_us = start_server(binary, host, args.yes)

    step(3, f"Download the model '{args.model}'")
    if canonical(args.model) in {canonical(name) for name in installed_models(host)}:
        info("Already downloaded.")
    else:
        size = KNOWN_SIZES.get(args.model)
        info("Downloading" + (f" ({size})" if size else "") + ". This is the slow step...")
        pull_model(host, args.model)
        info("Download complete.")

    step(4, "Install the official Python client (optional)")
    if args.no_python_client:
        info("Skipped (--no-python-client). The demo will use plain HTTP instead.")
        python = sys.executable
    else:
        python = install_python_client()

    step(5, "Smoke-test the model")
    smoke_test(host, args.model)

    extras = ""
    if args.model != DEFAULT_MODEL:
        extras += f" --model {args.model}"
    if args.host != DEFAULT_HOST:
        extras += f" --host {host}"
    print("\nAll set. Run the demo with:")
    print(f"    {pretty(python)} {pretty(DEMO_SCRIPT)}{extras}")
    if not DEMO_SCRIPT.exists():
        print(f"    (first put llm_cyber_eval_demo.py in {pretty(HERE)})")
    if started_by_us is not None:
        stop = (f"taskkill /PID {started_by_us.pid} /F" if os.name == "nt"
                else f"kill {started_by_us.pid}")
        print("\nThe server started by this script keeps running in the background.")
        print(f"    Stop it with:        {stop}")
        print(f"    Start it next time:  {pretty(binary)} serve   (or run this script again)")


def main() -> int:
    if sys.version_info < (3, 8):
        print("This script needs Python 3.8 or newer.", file=sys.stderr)
        return 1
    args = parse_args()
    try:
        run(args)
    except SetupError as exc:
        print(f"\nSTOPPED: {exc}", file=sys.stderr)
        return 1
    except (OSError, ValueError) as exc:  # e.g. the server vanished between two steps
        print(f"\nSTOPPED: lost contact with Ollama ({error_text(exc)}). "
              "Run this script again.", file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print("\nStopped. Run this script again to continue where it left off.", file=sys.stderr)
        return 130
    return 0


if __name__ == "__main__":
    sys.exit(main())
