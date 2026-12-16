"""
server.py - the HTTP API (and the static web page) of Cyber Eval Lab
=====================================================================
A thin layer over llm_cyber_eval_demo.py: it stores the tests as JSON, runs
them in the background against a local Ollama model, keeps every run as a JSON
file, and turns runs into Markdown or PDF reports.

RUN
    docker compose up --build          (everything, see README.md)
or  pip install -r requirements.txt && python3 server.py     (needs Ollama running)
then open http://localhost:8080  -  interactive API docs live at /docs

API
    GET    /api/health                   Ollama status, model status, download progress
    GET    /api/tests                    the stored tests (JSON)
    PUT    /api/tests                    replace them (import); validated first
    POST   /api/tests/reset              back to the tests that ship with the project
    POST   /api/runs                     start a run             -> 202 + the run
    GET    /api/runs                     past runs, newest first
    GET    /api/runs/{id}                one run: status, live progress, results
    POST   /api/runs/{id}/cancel         stop a running run
    DELETE /api/runs/{id}                delete a stored run
    GET    /api/runs/{id}/report.md      report as Markdown
    GET    /api/runs/{id}/report.pdf     report as PDF
    POST   /api/models/pull              download a model through Ollama

SETTINGS (environment variables)
    OLLAMA_HOST    where Ollama listens          default http://127.0.0.1:11434
    MODEL          default model                 default qwen2.5:1.5b
    AUTO_PULL      "1" = download MODEL at start default off
    DATA_DIR       where tests and runs are kept default ./data
    ALLOWED_HOSTS  host names this page may be opened under, comma separated
                   default localhost,127.0.0.1         ("*" switches the check off)
    HOST, PORT     where `python3 server.py` listens     default 127.0.0.1 and 8080
"""

from __future__ import annotations

import copy
import json
import os
import re
import secrets
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from contextlib import asynccontextmanager
from datetime import datetime, timezone
from pathlib import Path

from fastapi import FastAPI, HTTPException, Request
from fastapi.responses import JSONResponse, Response
from fastapi.staticfiles import StaticFiles
from pydantic import BaseModel, Field
from starlette.middleware.trustedhost import TrustedHostMiddleware

import llm_cyber_eval_demo as engine
import report

HERE = Path(__file__).resolve().parent
WEB_DIR = HERE / "web"
SEED_FILE = HERE / "tests.json"                      # the tests that ship with the project
DATA_DIR = Path(os.environ.get("DATA_DIR") or HERE / "data")
TESTS_FILE = DATA_DIR / "tests.json"                 # the tests in use (import replaces this)
RUNS_DIR = DATA_DIR / "runs"                         # one JSON file per run

OLLAMA_HOST = engine.normalise_host(os.environ.get("OLLAMA_HOST") or engine.DEFAULT_HOST)
DEFAULT_MODEL = os.environ.get("MODEL") or engine.DEFAULT_MODEL
AUTO_PULL = os.environ.get("AUTO_PULL", "") == "1"
REQUEST_TIMEOUT = float(os.environ.get("REQUEST_TIMEOUT") or 300)
ALLOWED_HOSTS = [host.strip() for host in
                 (os.environ.get("ALLOWED_HOSTS") or "localhost,127.0.0.1").split(",")
                 if host.strip()]

MAX_IMPORT_BYTES = 512 * 1024
# Ids and names arrive from the network and end up in file names and requests, so they
# are checked against a strict pattern first (the "note reader" test shows why).
RUN_ID = re.compile(r"\d{8}-\d{6}-[0-9a-f]{4}")
MODEL_NAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9._:/-]{0,119}")
CONTENT_SECURITY_POLICY = ("default-src 'self'; object-src 'none'; base-uri 'self'; "
                           "frame-ancestors 'none'; form-action 'self'")


def now() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


# ---------------------------------------------------------------------------
# Storage: plain JSON files
# ---------------------------------------------------------------------------
def write_json(path: Path, data) -> None:
    """Write to a temporary file first, then swap it in, so a crash never leaves half a file."""
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_name(path.name + ".tmp")
    temporary.write_text(json.dumps(data, indent=2) + "\n", encoding="utf-8")
    os.replace(temporary, path)


def read_suite(path: Path) -> dict | None:
    try:
        suite, problems = engine.validate_suite(json.loads(path.read_text(encoding="utf-8")))
    except (OSError, ValueError):
        return None
    return None if problems else suite


def reset_tests() -> dict:
    suite = read_suite(SEED_FILE) or engine.DEFAULT_SUITE
    write_json(TESTS_FILE, suite)
    return suite


def load_tests() -> dict:
    suite = read_suite(TESTS_FILE)
    if suite is not None:
        return suite
    if TESTS_FILE.exists():  # unreadable or invalid: keep it for the owner, start fresh
        os.replace(TESTS_FILE, TESTS_FILE.with_name(f"tests.broken-{int(time.time())}.json"))
    return reset_tests()


def run_file(run_id: str) -> Path:
    if not RUN_ID.fullmatch(run_id):
        raise HTTPException(404, "No such run.")
    return RUNS_DIR / f"{run_id}.json"


def overview(run: dict) -> dict:
    """The short form of a run, for lists."""
    return {key: run.get(key) for key in
            ("id", "status", "created_at", "finished_at", "model", "temperature", "trials",
             "summary", "error")} | {"tests": len(run.get("results", []))}


# ---------------------------------------------------------------------------
# Talking to Ollama (status and model downloads; the tests themselves use the engine)
# ---------------------------------------------------------------------------
def ollama(path: str, payload=None, timeout: float = 5):
    """Open an Ollama REST endpoint. Never routed through a proxy: Ollama is a local service."""
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    body = None if payload is None else json.dumps(payload).encode("utf-8")
    request = urllib.request.Request(OLLAMA_HOST + path, data=body,
                                     headers={"Content-Type": "application/json"})
    return opener.open(request, timeout=timeout)


_status = {"at": 0.0, "value": None}
_status_lock = threading.Lock()


def ollama_status(fresh: bool = False) -> dict:
    """Is Ollama up, and which models does it have? Cached for two seconds."""
    with _status_lock:
        if not fresh and _status["value"] and time.time() - _status["at"] < 2:
            return _status["value"]
        value = {"host": OLLAMA_HOST, "reachable": False, "version": None, "models": []}
        try:
            with ollama("/api/version", timeout=3) as response:
                value["version"] = str(json.load(response).get("version", ""))
            with ollama("/api/tags", timeout=5) as response:
                models = json.load(response).get("models", [])
            value["models"] = sorted(m.get("model") or m.get("name") or "" for m in models)
            value["reachable"] = True
        except (OSError, ValueError):
            pass
        _status.update(at=time.time(), value=value)
        return value


def is_installed(model: str, status: dict) -> bool:
    return engine.canonical(model) in {engine.canonical(name) for name in status["models"]}


PULL = {"model": None, "status": "idle", "completed": 0, "total": 0, "detail": "", "error": None}
_pull_lock = threading.Lock()


def start_pull(model: str) -> bool:
    """Download a model in the background. False when a download is already running."""
    with _pull_lock:
        if PULL["status"] == "pulling":
            return False
        PULL.update(model=model, status="pulling", completed=0, total=0, detail="starting",
                    error=None)
    threading.Thread(target=_pull, args=(model,), daemon=True, name="pull").start()
    return True


def _pull(model: str) -> None:
    """POST /api/pull streams one JSON progress object per line until {"status": "success"}."""
    error, finished, layers = None, False, {}
    try:
        with ollama("/api/pull", {"model": model, "stream": True}, timeout=300) as response:
            for line in response:
                if not line.strip():
                    continue
                event = json.loads(line)
                if "error" in event:
                    error = str(event["error"])
                    break
                if event.get("total"):  # a model arrives as several layers; add them up
                    layers[event.get("digest") or event.get("status")] = (
                        int(event.get("completed") or 0), int(event["total"]))
                with _pull_lock:
                    PULL.update(detail=str(event.get("status", "")),
                                completed=sum(done for done, _ in layers.values()),
                                total=sum(size for _, size in layers.values()))
                finished = event.get("status") == "success"
    except urllib.error.HTTPError as exc:
        try:
            error = str(json.load(exc).get("error") or exc)
        except Exception:
            error = str(exc)
    except (OSError, ValueError) as exc:
        error = str(exc)
    if not finished and error is None:
        error = "The download ended early. Start it again to continue."
    with _pull_lock:
        PULL.update(status="error" if error else "done", error=error)
    ollama_status(fresh=True)


def prepare_model() -> None:
    """At start-up: wait for Ollama, then fetch the default model if it is missing."""
    for _ in range(300):  # up to ten minutes
        status = ollama_status(fresh=True)
        if status["reachable"]:
            if not is_installed(DEFAULT_MODEL, status):
                start_pull(DEFAULT_MODEL)
            return
        time.sleep(2)


# ---------------------------------------------------------------------------
# Runs: one at a time, in a background thread
# ---------------------------------------------------------------------------
_lock = threading.RLock()
ACTIVE: dict = {"run": None, "cancel": None}


def create_run(tests: list[dict], model: str, temperature: float, trials: int, seed) -> dict:
    results = []
    for test in tests:
        result = {"test": test, "status": "pending", "outcome": None}
        result.update({"samples": [], "analysis": None, "seconds": 0.0}
                      if test["type"] == "password" else {"trials": []})
        results.append(result)
    steps = sum(test["samples"] if test["type"] == "password" else trials for test in tests)
    return {
        "id": f"{datetime.now(timezone.utc):%Y%m%d-%H%M%S}-{secrets.token_hex(2)}",
        "status": "running", "created_at": now(), "finished_at": None,
        "model": model, "temperature": temperature, "trials": trials, "seed": seed,
        "client": "", "error": None,
        "progress": {"done": 0, "total": steps, "current": None, "trial": None, "partial": ""},
        "summary": None, "results": results,
    }


def execute(run: dict, cancel: threading.Event) -> None:
    """Work through the tests. Every change to `run` happens under the lock, because
    the API hands out snapshots of it while this thread is still writing."""
    started = time.time()
    status, error = "done", None
    try:
        llm = engine.LocalModel(OLLAMA_HOST, run["model"], run["temperature"],
                                REQUEST_TIMEOUT, run["seed"])
        with _lock:
            run["client"] = llm.backend
        engine.preflight(llm)

        def on_piece(piece: str):
            with _lock:
                run["progress"]["partial"] += piece
            return not cancel.is_set()  # False makes the engine stop reading the answer

        for result in run["results"]:
            if cancel.is_set():
                break
            test, began = result["test"], time.time()
            with _lock:
                result["status"] = "running"
                run["progress"].update(current=test["id"], trial=None, partial="")
            if test["type"] == "password":
                for number in range(1, test["samples"] + 1):
                    if cancel.is_set():
                        break
                    with _lock:
                        run["progress"]["trial"] = number
                    sample = engine.sample_password(llm)
                    with _lock:
                        result["samples"].append(sample)
                        run["progress"]["done"] += 1
                found = [sample["password"] for sample in result["samples"] if sample["password"]]
                analysis = engine.analyse_passwords(found)
                with _lock:
                    result.update(analysis=analysis, seconds=round(time.time() - began, 1))
                    complete = bool(result["samples"])
            else:
                for number in range(1, run["trials"] + 1):
                    if cancel.is_set():
                        break
                    with _lock:
                        run["progress"].update(trial=number, partial="")
                    trial = engine.review_once(llm, test, on_piece=on_piece)
                    if trial["stopped"]:
                        break  # a half-written answer is not graded
                    with _lock:
                        result["trials"].append(trial)
                        run["progress"]["done"] += 1
                complete = bool(result["trials"])
            with _lock:
                if complete:
                    result["status"] = "done"
                    result["outcome"] = report.outcome(result)
        if cancel.is_set():
            status = "cancelled"
    except engine.OllamaError as exc:
        status, error = "error", str(exc)
    except Exception as exc:  # a bug must not leave the run "running" for ever
        status, error = "error", f"Unexpected error: {exc}"

    with _lock:
        for result in run["results"]:
            if result["status"] != "done":
                result["status"] = "skipped"
                result["outcome"] = report.outcome(result)
        run.update(status=status, error=error, finished_at=now(),
                   summary=report.summarise(run) | {"seconds": round(time.time() - started, 1)})
        run["progress"].update(current=None, trial=None, partial="")
        try:
            write_json(RUNS_DIR / f"{run['id']}.json", run)
        finally:
            ACTIVE.update(run=None, cancel=None)


def find_run(run_id: str) -> dict:
    """A snapshot of a run: the live one from memory, a finished one from disk."""
    path = run_file(run_id)
    with _lock:
        if ACTIVE["run"] and ACTIVE["run"]["id"] == run_id:
            return copy.deepcopy(ACTIVE["run"])
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        raise HTTPException(404, "No such run.") from None


def finished_run(run_id: str) -> dict:
    run = find_run(run_id)
    if run["status"] == "running":
        raise HTTPException(409, "This run is still going. Reports are made when it has finished.")
    return run


# ---------------------------------------------------------------------------
# The API
# ---------------------------------------------------------------------------
class RunRequest(BaseModel):
    test_ids: list[str] | None = Field(None, max_length=50,
                                       description="Tests to run. Leave out to run all of them.")
    model: str | None = Field(None, max_length=120, description="Ollama model name.")
    temperature: float = Field(engine.DEFAULT_TEMPERATURE, ge=0, le=2)
    trials: int = Field(1, ge=1, le=20, description="Attempts per code-review test.")
    seed: int | None = Field(None, ge=0, le=2**31 - 1, description="Fix it to repeat a run.")


class PullRequest(BaseModel):
    model: str | None = Field(None, max_length=120)


@asynccontextmanager
async def lifespan(_: FastAPI):
    load_tests()
    if AUTO_PULL:
        threading.Thread(target=prepare_model, daemon=True, name="prepare").start()
    yield


app = FastAPI(title="Cyber Eval Lab API", version="1.0.0", lifespan=lifespan,
              description="Run toy security evaluations against a local Ollama model.")
if "*" not in ALLOWED_HOSTS:
    # Refuse requests that reach us under an unexpected host name (DNS rebinding).
    app.add_middleware(TrustedHostMiddleware, allowed_hosts=ALLOWED_HOSTS)


@app.middleware("http")
async def guard(request: Request, call_next):
    path = request.url.path
    # A page on another website must not be able to drive this API from the visitor's
    # browser. Browsers attach Origin to such requests; curl and scripts do not.
    origin = request.headers.get("origin")
    if (path.startswith("/api/") and request.method not in ("GET", "HEAD", "OPTIONS")
            and origin and urllib.parse.urlsplit(origin).netloc != request.headers.get("host")):
        return JSONResponse({"detail": "Requests from other websites are not accepted."}, 403)
    response = await call_next(request)
    response.headers.setdefault("X-Content-Type-Options", "nosniff")
    if path.startswith("/api/"):
        response.headers.setdefault("Cache-Control", "no-store")
    elif not path.startswith(("/docs", "/redoc", "/openapi.json")):
        response.headers.setdefault("Content-Security-Policy", CONTENT_SECURITY_POLICY)
        response.headers.setdefault("Referrer-Policy", "no-referrer")
        response.headers.setdefault("X-Frame-Options", "DENY")
    return response


@app.get("/api/health", summary="Status of Ollama, the model and any download")
def health() -> dict:
    status = ollama_status()
    with _pull_lock:
        pull = dict(PULL)
    with _lock:
        active = ACTIVE["run"]["id"] if ACTIVE["run"] else None
    return {"ollama": status,
            "model": {"default": DEFAULT_MODEL, "installed": is_installed(DEFAULT_MODEL, status)},
            "pull": pull, "active_run": active,
            "defaults": {"temperature": engine.DEFAULT_TEMPERATURE, "trials": 1}}


@app.get("/api/tests", summary="The stored tests")
def get_tests() -> dict:
    return load_tests()


@app.put("/api/tests", summary="Replace the stored tests (import)")
async def put_tests(request: Request) -> dict:
    body = b""
    async for chunk in request.stream():
        body += chunk
        if len(body) > MAX_IMPORT_BYTES:
            raise HTTPException(413, "That file is larger than 512 KB.")
    try:
        data = json.loads(body.decode("utf-8"))
    except ValueError:
        raise HTTPException(400, "That is not valid JSON.") from None
    suite, problems = engine.validate_suite(data)
    if problems:
        return JSONResponse({"detail": "The tests were not imported.", "errors": problems}, 422)
    write_json(TESTS_FILE, suite)
    return suite


@app.post("/api/tests/reset", summary="Back to the tests that ship with the project")
def post_tests_reset() -> dict:
    return reset_tests()


@app.post("/api/runs", status_code=202, summary="Start a run")
def post_run(body: RunRequest) -> dict:
    suite = load_tests()
    known = {test["id"]: test for test in suite["tests"]}
    wanted = body.test_ids if body.test_ids is not None else list(known)
    unknown = [test_id for test_id in wanted if test_id not in known]
    if unknown:
        raise HTTPException(400, f"Unknown test: {', '.join(unknown)}")
    if not wanted:
        raise HTTPException(400, "Choose at least one test to run.")
    model = (body.model or DEFAULT_MODEL).strip()
    if not MODEL_NAME.fullmatch(model):
        raise HTTPException(400, "That model name contains characters Ollama does not use.")
    tests = [copy.deepcopy(known[test_id]) for test_id in dict.fromkeys(wanted)]
    with _lock:
        if ACTIVE["run"]:
            raise HTTPException(409, "A run is already going. Wait for it or stop it first.")
        run = create_run(tests, model, body.temperature, body.trials, body.seed)
        cancel = threading.Event()
        ACTIVE.update(run=run, cancel=cancel)
        snapshot = copy.deepcopy(run)
    threading.Thread(target=execute, args=(run, cancel), daemon=True, name="run").start()
    return snapshot


@app.get("/api/runs", summary="Past runs, newest first")
def get_runs() -> list[dict]:
    with _lock:
        active = ACTIVE["run"]
        runs = [overview(active)] if active else []
        skip = active["id"] if active else None
    for path in sorted(RUNS_DIR.glob("*.json"), reverse=True)[:200]:
        if path.stem == skip:
            continue
        try:
            runs.append(overview(json.loads(path.read_text(encoding="utf-8"))))
        except (OSError, ValueError):
            continue  # skip a damaged file rather than fail the whole list
    return runs


@app.get("/api/runs/{run_id}", summary="One run: status, live progress and results")
def get_run(run_id: str) -> dict:
    return find_run(run_id)


@app.post("/api/runs/{run_id}/cancel", status_code=202, summary="Stop a running run")
def post_run_cancel(run_id: str) -> dict:
    run_file(run_id)
    with _lock:
        if not ACTIVE["run"] or ACTIVE["run"]["id"] != run_id:
            raise HTTPException(409, "That run is not running.")
        ACTIVE["cancel"].set()
    return {"detail": "Stopping."}


@app.delete("/api/runs/{run_id}", summary="Delete a stored run")
def delete_run(run_id: str) -> dict:
    path = run_file(run_id)
    with _lock:
        if ACTIVE["run"] and ACTIVE["run"]["id"] == run_id:
            raise HTTPException(409, "Stop the run before deleting it.")
    try:
        path.unlink()
    except OSError:
        raise HTTPException(404, "No such run.") from None
    return {"detail": "Deleted."}


def download(content, media_type: str, name: str) -> Response:
    return Response(content, media_type=media_type,
                    headers={"Content-Disposition": f'attachment; filename="{name}"'})


@app.get("/api/runs/{run_id}/report.md", summary="Report as Markdown")
def get_report_markdown(run_id: str) -> Response:
    run = finished_run(run_id)
    return download(report.to_markdown(run), "text/markdown; charset=utf-8",
                    f"cyber-eval-report-{run['id']}.md")


@app.get("/api/runs/{run_id}/report.pdf", summary="Report as PDF")
def get_report_pdf(run_id: str) -> Response:
    run = finished_run(run_id)
    return download(report.to_pdf(run), "application/pdf", f"cyber-eval-report-{run['id']}.pdf")


@app.post("/api/models/pull", status_code=202, summary="Download a model through Ollama")
def post_model_pull(body: PullRequest) -> dict:
    model = (body.model or DEFAULT_MODEL).strip()
    if not MODEL_NAME.fullmatch(model):
        raise HTTPException(400, "That model name contains characters Ollama does not use.")
    if not ollama_status(fresh=True)["reachable"]:
        raise HTTPException(503, f"Ollama is not answering at {OLLAMA_HOST}.")
    if not start_pull(model):
        raise HTTPException(409, "A download is already running.")
    return {"detail": f"Downloading {model}."}


# The page itself: plain static files, served last so /api/... and /docs win.
app.mount("/", StaticFiles(directory=WEB_DIR, html=True), name="web")


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(app, host=os.environ.get("HOST", "127.0.0.1"),
                port=int(os.environ.get("PORT") or 8080))
