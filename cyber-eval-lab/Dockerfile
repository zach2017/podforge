# The web page and API of Cyber Eval Lab.
# Ollama itself runs in its own container (see docker-compose.yml).
FROM python:3.13-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PIP_NO_CACHE_DIR=1 \
    PIP_DISABLE_PIP_VERSION_CHECK=1

# DejaVu fonts give the PDF reports wide Unicode coverage.
RUN apt-get update \
    && apt-get install -y --no-install-recommends fonts-dejavu-core \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app
COPY requirements.txt ./
RUN pip install -r requirements.txt

COPY llm_cyber_eval_demo.py report.py server.py tests.json ./
COPY web ./web

# Run as an unprivileged user. /data holds the stored tests and the saved runs.
RUN useradd --system --uid 10001 --create-home app \
    && mkdir /data \
    && chown app:app /data
USER app
ENV DATA_DIR=/data
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["python", "-c", "import urllib.request; urllib.request.urlopen('http://127.0.0.1:8080/api/health', timeout=4)"]

CMD ["uvicorn", "server:app", "--host", "0.0.0.0", "--port", "8080"]
