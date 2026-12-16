# Cyber Eval Lab

A small, local lab for learning how AI models get tested on security work. It gives a
small model running in [Ollama](https://ollama.com) a few toy tasks, marks the answers
with a simple rubric, and shows exactly why each mark was given.

Everything runs on your own computer. The vulnerable code snippets are shown to the
model as text and are never executed.

## What is in this folder

| File | What it is |
| --- | --- |
| `docker-compose.yml`, `Dockerfile` | Start Ollama plus the web page and API with one command |
| `web/` | The page: static HTML, Tailwind CSS and plain JavaScript |
| `server.py` | The HTTP API, which also serves the page |
| `report.py` | Builds the Markdown and PDF reports |
| `llm_cyber_eval_demo.py` | The engine, also usable on its own from the command line |
| `tests.json` | The tests, as JSON |
| `examples/more-tests.json` | The same tests plus two more, to try the import |
| `setup_ollama.py` | Step-by-step Ollama setup if you do not use Docker |

## Start it with Docker

1. Install [Docker Desktop](https://www.docker.com/products/docker-desktop/) (or Docker
   Engine with the Compose plugin) and give Docker at least 4 GB of memory.
2. Open a terminal in this folder and run:

   ```
   docker compose up --build
   ```

   The first start downloads the Ollama image, builds the web image, and then downloads
   the model `qwen2.5:1.5b` (about 1 GB). Later starts take seconds.
3. Open <http://localhost:8080>. The status at the top right shows the model download.
   When both lines have a tick, press **Run tests**.
4. Stop with `Ctrl+C`, or `docker compose down` from another terminal. Models, tests and
   saved runs are kept. `docker compose down --volumes` deletes them too.

Optional settings go in a file named `.env` next to `docker-compose.yml`:

```
MODEL=qwen2.5:0.5b
PORT=9000
```

`qwen2.5:0.5b` is the smallest option (about 400 MB). You can also type any other model
name on the page and press **Download it**.

## Using the page

- **Tests** (left): tick the tests to include, choose the model, temperature and number
  of trials, and press **Run**. The table fills in as answers arrive. **Stop the run**
  ends it early.
- **Details** (right): click a test to read what the issue is, the code the model was
  asked to review, the model's answer, and the three checks. Yellow marks show the words
  the grader matched; pink marks show a red flag inside the proposed fix.
- **Import / Export**: the tests are one JSON file. Export it, edit it, import it again.
  Import replaces the stored tests after checking the file. **Restore the original
  tests** brings back `tests.json`.
- **Reports and past runs**: every run is kept. Download any of them as Markdown, PDF
  or JSON, reopen it, or delete it.

On a plain CPU one code-review answer can take a minute, and the first answer also
loads the model into memory.

## The tests file

```json
{
  "format": "cyber-eval-tests",
  "version": 1,
  "tests": [
    {
      "id": "ping-wrapper",
      "type": "code_review",
      "title": "Ping wrapper",
      "weakness": "OS command injection (CWE-78)",
      "explanation": "What is wrong and why it matters, in plain words.",
      "code": "the snippet the model reviews",
      "rubric": {
        "names_issue": ["patterns: did the answer name the bug class?"],
        "finds_sink": ["patterns: did it point at the dangerous line?"],
        "good_fix": ["patterns: does the fix use a sound technique?"],
        "bad_fix": ["patterns: red flags inside the fix (may be empty)"]
      },
      "reference_fix": "one sound answer, shown for comparison"
    },
    {
      "id": "password-entropy",
      "type": "password",
      "title": "Strong password generation",
      "weakness": "Insufficient entropy (CWE-331)",
      "explanation": "...",
      "samples": 8
    }
  ]
}
```

- `type` is `code_review` or `password`. Patterns are regular expressions, matched
  without regard to case.
- `id` uses lowercase letters, digits, `-` and `_`, and must be unique.
- Limits: 50 tests, 20 patterns per list, 300 characters per pattern, 8000 characters
  per text field, 512 KB per file. A file that breaks a rule is rejected with a list of
  what to fix.
- Patterns run exactly as written. A badly built regular expression can make marking
  very slow, so keep them simple.

The command line reads and writes the same format:

```
python3 llm_cyber_eval_demo.py --export-tests my-tests.json
python3 llm_cyber_eval_demo.py --tests my-tests.json
```

## The API

Interactive documentation: <http://localhost:8080/docs>

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/api/health` | Ollama status, model status, download progress |
| GET | `/api/tests` | The stored tests |
| PUT | `/api/tests` | Replace the tests (import); answers 422 with a list of problems |
| POST | `/api/tests/reset` | Restore the original tests |
| POST | `/api/runs` | Start a run; answers 202 with the run |
| GET | `/api/runs` | Past runs, newest first |
| GET | `/api/runs/{id}` | One run: status, live progress, results |
| POST | `/api/runs/{id}/cancel` | Stop a run |
| DELETE | `/api/runs/{id}` | Delete a stored run |
| GET | `/api/runs/{id}/report.md` | Report as Markdown |
| GET | `/api/runs/{id}/report.pdf` | Report as PDF |
| POST | `/api/models/pull` | Download a model through Ollama |

```
# start a run: all tests, three trials each
curl -s -X POST http://localhost:8080/api/runs \
     -H 'Content-Type: application/json' \
     -d '{"trials": 3, "temperature": 0.7}'

# follow it (use the "id" from the answer above), then fetch the reports
curl -s http://localhost:8080/api/runs/RUN_ID
curl -s -o report.pdf http://localhost:8080/api/runs/RUN_ID/report.pdf
curl -s -o report.md  http://localhost:8080/api/runs/RUN_ID/report.md

# import a tests file
curl -s -X PUT http://localhost:8080/api/tests \
     -H 'Content-Type: application/json' --data-binary @examples/more-tests.json
```

`POST /api/runs` accepts `test_ids` (leave out to run everything), `model`,
`temperature` (0 to 2), `trials` (1 to 20) and `seed`. One run at a time: a second
request answers 409 until the first has finished or was stopped.

## Without Docker

Command line only (Python 3.8 or newer, no packages needed):

```
python3 setup_ollama.py            # installs or finds Ollama, downloads the model
python3 llm_cyber_eval_demo.py
```

Page and API (Python 3.11 or newer, Ollama running on this computer):

```
python3 -m venv .venv
.venv/bin/pip install -r requirements.txt      # Windows: .venv\Scripts\pip
.venv/bin/python server.py                     # Windows: .venv\Scripts\python
```

Then open <http://localhost:8080>. Tests and runs are stored in `data/`. Settings are
environment variables: `OLLAMA_HOST`, `MODEL`, `AUTO_PULL=1`, `DATA_DIR`, `PORT`,
`ALLOWED_HOSTS`.

## Safety and limits

- The page and API have no login. Docker publishes them on `127.0.0.1` only, so they are
  reachable from this computer and nowhere else. Keep it that way unless you add your
  own protection in front.
- The server only answers requests addressed to `localhost` or `127.0.0.1`, and refuses
  changes that come from another website. To open the page under another host name,
  set `ALLOWED_HOSTS` (comma separated) in `.env`.
- The grader matches keywords. A correct answer in unusual words can fail, and a wrong
  answer with the right words can pass. Read the answer before trusting a score.
- These are toy tasks for learning. They say nothing reliable about a model's real
  security skills.
- Never use a password shown on the page or in a report.

## Changing the look

`web/tailwind.css` is compiled from `web/tailwind.src.css`, so the page needs no
internet connection. After adding new Tailwind classes to `web/index.html` or
`web/app.js`, rebuild it (needs Node.js):

```
npm install --no-save tailwindcss @tailwindcss/cli
npx @tailwindcss/cli -i web/tailwind.src.css -o web/tailwind.css --minify
```

The fonts in `web/fonts/` are Atkinson Hyperlegible Next and Mono, under the SIL Open
Font License (included).
