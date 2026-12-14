#!/usr/bin/env python3
"""Click through the whole dashboard in a headless browser.

Starts the local dev stack (dashboard, provisioner and signer in one process,
against a simulated cluster), then signs in and exercises every action the UI
offers: create, scale, attach a volume, issue certificates (generated key and
pasted public key), assign, revoke, stop, start, restart, delete, sign out.
Downloaded keys and certificates are verified with ssh-keygen. Any console
error (which is how a Content-Security-Policy violation would show up) fails
the run.

    pip install playwright && playwright install chromium
    (cd web && npm ci && npm run build)
    python3 hack/ui-flow.py [--screenshots DIR]

Set PODFORGE_CHROME to the path of an installed Chrome/Chromium to use that
instead of Playwright's own browser.
"""

import argparse
import asyncio
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request

from playwright.async_api import async_playwright, expect

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
TOKEN = "podforge-dev-token"
problems, steps = [], []
SHOTS = None


def ok(msg):
    steps.append(msg)
    print("  ok   ", msg, flush=True)


async def shot(page, name):
    if SHOTS:
        await page.screenshot(path=os.path.join(SHOTS, name + ".png"), full_page=True)


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def start_devstack(port):
    static = os.path.join(ROOT, "web", "dist")
    if not os.path.exists(os.path.join(static, "app.css")):
        sys.exit("web/dist is missing: run `make web` (or cd web && npm ci && npm run build) first")
    binary = os.path.join(tempfile.mkdtemp(), "devstack")
    subprocess.run(["go", "build", "-o", binary, "./cmd/devstack"], cwd=os.path.join(ROOT, "src"), check=True)
    proc = subprocess.Popen([binary, "--listen", f"127.0.0.1:{port}", "--static-dir", static, "--seed",
                             "--start-delay", "1500ms", "--token", TOKEN], stdout=subprocess.DEVNULL)
    for _ in range(100):
        try:
            urllib.request.urlopen(f"http://127.0.0.1:{port}/healthz", timeout=1)
            return proc
        except OSError:
            time.sleep(0.1)
    proc.kill()
    sys.exit("the dev stack did not start (is ssh-keygen installed?)")


async def main(BASE):
    async with async_playwright() as p:
        launch = {"args": ["--disable-background-networking", "--disable-component-update", "--disable-sync", "--no-first-run"]}
        if os.geteuid() == 0:
            launch["args"].append("--no-sandbox")
        if os.environ.get("PODFORGE_CHROME"):
            launch["executable_path"] = os.environ["PODFORGE_CHROME"]
        browser = await p.chromium.launch(**launch)
        ctx = await browser.new_context(viewport={"width": 1360, "height": 900}, accept_downloads=True)
        await ctx.grant_permissions(["clipboard-read", "clipboard-write"], origin=BASE)
        page = await ctx.new_page()
        page.set_default_timeout(15000)
        page.on("console", lambda m: problems.append(f"console.{m.type}: {m.text}") if m.type in ("error", "warning") else None)
        page.on("pageerror", lambda e: problems.append(f"pageerror: {e}"))
        await page.goto(BASE)
        await page.fill("#login-token", TOKEN)
        await page.keyboard.press("Enter")
        await page.wait_for_selector("#workspaces-table:not([hidden])")
        ok("signed in with the keyboard (Enter submits)")
        await page.wait_for_timeout(2500)
        await page.click("button[aria-controls=detail-api]")
        await shot(page, "workspaces")
        await page.click("button[aria-controls=detail-api]")

        # --- create workspace
        await page.click("#open-create-workspace")
        await page.click("#dlg-workspace button[type=submit]")
        await expect(page.locator("#dlg-workspace [data-error]")).to_be_visible()
        ok("empty name is rejected in the dialog: " + (await page.inner_text("#dlg-workspace [data-error]"))[:60])
        await page.fill("#ws-name", "api")           # duplicate -> server-side 409 shown inline
        await page.click("#dlg-workspace button[type=submit]")
        await expect(page.locator("#dlg-workspace [data-error]")).to_contain_text("already exists")
        ok("server-side errors are shown inside the dialog")
        await page.fill("#ws-name", "web")
        await page.fill("#ws-replicas", "2")
        await page.click("#dlg-workspace button[type=submit]")
        await expect(page.locator("#dlg-workspace")).not_to_have_attribute("open", "")
        row = page.locator("#workspaces-body > tr", has=page.locator("th button", has_text=re.compile(r"^\s*▾?▸?\s*web$")))
        await expect(row.locator(".status")).to_have_text("Running", timeout=20000)
        await expect(row).to_contain_text("2 of 2 ready")
        ok("created workspace web; it reached Running with 2 of 2 pods")

        # --- scale with the replica strip
        await page.click('button[aria-label="Scale web to 3 pods"]')
        await expect(row).to_contain_text("3 of 3 ready", timeout=20000)
        ok("scaled to 3 pods by clicking the third position")
        await expect(page.locator("#detail-web .sub-table tbody tr")).to_have_count(3)
        await page.click('#detail-web button:has-text("Copy SSH command") >> nth=1')
        clip = await page.evaluate("navigator.clipboard.readText()")
        assert clip == "ssh web-1.ssh.podforge.localhost", clip
        ok("copied: " + clip)
        href = await page.get_attribute('#detail-web a:has-text("Open web page") >> nth=0', "href")
        assert href == "https://web-0.podforge.localhost:8443", href
        ok("pod link: " + href)

        # --- volumes
        await page.click('a[data-nav="volumes"]')
        await page.click("#open-create-volume")
        await page.fill("#vol-name", "cache")
        await page.click("#dlg-volume button[type=submit]")
        vrow = page.locator("#volumes-body > tr", has=page.locator("th", has_text=re.compile(r"^cache$")))
        await expect(vrow).to_be_visible()
        await vrow.locator('button:has-text("Attach")').click()
        await page.select_option("#attach-workspace", "web")
        await page.fill("#attach-path", "/etc/passwd")
        await page.click("#dlg-attach button[type=submit]")
        await expect(page.locator("#dlg-attach [data-error]")).to_contain_text("reserved")
        ok("mounting over /etc is refused: " + (await page.inner_text("#dlg-attach [data-error]"))[:70])
        await page.fill("#attach-path", "/cache")
        await page.click("#dlg-attach button[type=submit]")
        await expect(vrow).to_contain_text("web at /cache")
        await expect(vrow.get_by_role("button", name="Delete", exact=True)).to_be_disabled()
        ok("volume attached; delete is disabled while it is mounted")
        await shot(page, "volumes")
        await page.click('a[data-nav="workspaces"]')
        await expect(row.locator(".status")).to_have_text("Updating", timeout=10000)
        await expect(row.locator(".status")).to_have_text("Running", timeout=40000)
        await expect(page.locator("#detail-web")).to_contain_text("cache at /cache")
        ok("attaching rolled the pods: Updating, then Running again with the volume listed")

        # --- certificates: generated key
        await page.click('a[data-nav="certificates"]')
        await page.click("#open-issue-cert")
        await page.fill("#cert-label", "tester")
        await page.check('#dlg-cert input[value="generate"]')
        await expect(page.locator("#cert-key-field")).to_be_hidden()
        await page.check('#cert-workspaces input[value="web"]')
        await page.click("#dlg-cert button[type=submit]")
        await page.wait_for_selector("#dlg-issued[open]")
        await shot(page, "issued-certificate")
        await page.click("#issued-close")
        await expect(page.locator("#issued-close")).to_have_text("Close without downloading the key")
        await expect(page.locator("#dlg-issued")).to_have_attribute("open", "")
        ok("closing without downloading the private key asks once more")
        async with page.expect_download() as d1:
            await page.click("#issued-download-key")
        key_path = await (await d1.value).path()
        async with page.expect_download() as d2:
            await page.click("#issued-download-cert")
        dl2 = await d2.value
        cert_path = await dl2.path()
        key, cert = open(key_path).read(), open(cert_path).read()
        assert key.startswith("-----BEGIN OPENSSH PRIVATE KEY-----"), key[:40]
        assert cert.startswith("ssh-ed25519-cert-v01@openssh.com "), cert[:40]
        assert dl2.suggested_filename == "podforge-tester-cert.pub", dl2.suggested_filename
        # the downloaded pair must be a real, matching key + certificate
        d = tempfile.mkdtemp()
        open(f"{d}/k", "w").write(key); os.chmod(f"{d}/k", 0o600); open(f"{d}/k-cert.pub", "w").write(cert)
        info = subprocess.run(["ssh-keygen", "-L", "-f", f"{d}/k-cert.pub"], capture_output=True, text=True).stdout
        pub = subprocess.run(["ssh-keygen", "-y", "-f", f"{d}/k"], capture_output=True, text=True).stdout.split()[1]
        assert "user certificate" in info and "podforge:" in info and ":tester" in info, info
        assert "permit-agent-forwarding" not in info, info
        fp = subprocess.run(["ssh-keygen", "-l", "-f", f"{d}/k"], capture_output=True, text=True).stdout.split()[1]
        assert fp in info, (fp, info)
        ok("downloaded key and certificate verify with ssh-keygen and belong together (" + fp[:20] + "...)")
        await page.click("#issued-close")
        await expect(page.locator("#dlg-issued")).not_to_have_attribute("open", "")
        crow = page.locator("#certificates-body > tr", has=page.locator("th", has_text="tester"))
        await expect(crow).to_contain_text("web")
        await expect(crow.locator(".status")).to_have_text("Active")

        # --- certificates: pasted public key
        subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "me@laptop", "-f", f"{d}/mine"], check=True)
        await page.click("#open-issue-cert")
        await page.fill("#cert-label", "pasted")
        await page.fill("#cert-key", "ssh-rsa AAAAB3NzaC1yc2E= short")
        await page.click("#dlg-cert button[type=submit]")
        await expect(page.locator("#dlg-cert [data-error]")).to_be_visible()
        ok("bad public key is explained: " + (await page.inner_text("#dlg-cert [data-error]"))[:70])
        await page.fill("#cert-key", open(f"{d}/mine.pub").read())
        await page.select_option("#cert-ttl", "3600")
        await page.click("#dlg-cert button[type=submit]")
        await page.wait_for_selector("#dlg-issued[open]")
        await expect(page.locator("#issued-private")).to_be_hidden()
        usage = await page.inner_text("#issued-usage")
        assert "scripts/pf-ssh <pod>" in usage and "Set up your SSH client" in usage, usage
        await page.keyboard.press("Escape")
        await expect(page.locator("#dlg-issued")).not_to_have_attribute("open", "")
        ok("signing a pasted public key returns no private key; Escape closes the dialog")

        # --- "Set up your SSH client": the commands must work when pasted
        await page.click("#connect-help summary")
        setup = await page.inner_text("#connect-setup")
        await page.click('button[data-copy="#connect-setup"]')
        assert (await page.evaluate("navigator.clipboard.readText()")).strip() == setup.strip(), "the copy button copies something else"
        home = tempfile.mkdtemp()
        for shell in ("sh", "bash", "zsh"):
            if shutil.which(shell) is None:
                continue
            for _ in range(2):   # twice: running it again must be harmless
                subprocess.run([shell], input=setup + "\n", text=True, check=True,
                               env={"HOME": home, "PATH": os.environ["PATH"]}, capture_output=True)
        known = open(f"{home}/.ssh/known_hosts_podforge").read()
        config = open(f"{home}/.ssh/config").read()
        meta = await page.evaluate("fetch('/api/v1/meta').then(r => r.json())")
        assert known == meta["ssh"]["knownHosts"] + "\n", known
        assert config.count("Host *.ssh.podforge.localhost\n") == 1 and "UserKnownHostsFile ~/.ssh/known_hosts_podforge" in config, config
        await page.click("#connect-help summary")
        ok("the SSH client setup commands run as pasted (sh, bash, zsh where installed) and are safe to repeat")
        prow = page.locator("#certificates-body > tr", has=page.locator("th", has_text="pasted"))
        await expect(prow.locator(".status")).to_have_text("Expires soon")
        await prow.locator('button:has-text("Assign")').click()
        await page.check('#assign-workspaces input[value="web"]')
        await page.click("#dlg-assign button[type=submit]")
        await expect(prow).to_contain_text("web")
        ok("assigned the second certificate to web")
        await shot(page, "certificates")

        # --- revoke, then remove
        await crow.locator('button:has-text("Revoke")').click()
        await page.click("#confirm-ok")
        await expect(crow.locator(".status")).to_have_text("Revoked")
        await expect(crow.locator('button:has-text("Assign")')).to_have_count(0)
        await crow.locator('button:has-text("Remove")').click()
        await expect(crow).to_have_count(0)
        ok("revoked the first certificate, then removed its record")

        # --- stop / start / restart / delete
        await page.click('a[data-nav="workspaces"]')
        await expect(page.locator("#detail-web")).to_contain_text("1 certificate can log in")
        await row.get_by_role("button", name="Stop", exact=True).click()
        await page.click("#dlg-confirm [data-close]")           # cancel first
        await expect(row.locator(".status")).to_have_text("Running")
        await row.get_by_role("button", name="Stop", exact=True).click()
        await page.click("#confirm-ok")
        await expect(row.locator(".status")).to_have_text("Stopped", timeout=20000)
        await expect(row.get_by_role("button", name="Restart", exact=True)).to_be_disabled()
        ok("stop asks first; cancelling keeps it running; confirming stops it")
        await row.get_by_role("button", name="Start", exact=True).click()
        await expect(row.locator(".status")).to_have_text("Running", timeout=20000)
        await expect(row).to_contain_text("3 of 3 ready")
        ok("start brings back all 3 pods")
        await row.get_by_role("button", name="Restart", exact=True).click()
        await page.click("#confirm-ok")
        await expect(row.locator(".status")).not_to_have_text("Running", timeout=10000)
        await expect(row.locator(".status")).to_have_text("Running", timeout=40000)
        ok("restart rolls the pods and returns to Running")
        await row.get_by_role("button", name="Delete", exact=True).click()
        await page.check("#confirm-option-input")
        await page.click("#confirm-ok")
        await expect(row).to_have_count(0, timeout=20000)
        await page.click('a[data-nav="volumes"]')
        await expect(page.locator("#volumes-body")).not_to_contain_text("home-web-")
        await expect(vrow).to_contain_text("Not mounted")
        await vrow.get_by_role("button", name="Delete", exact=True).click()
        await page.click("#confirm-ok")
        await expect(vrow).to_have_count(0)
        ok("deleted web with its home volumes; the shared volume survived until deleted explicitly")

        # --- keyboard focus survives a re-render caused by a background refresh
        await page.click('a[data-nav="workspaces"]')
        api_row = page.locator("#workspaces-body > tr", has=page.locator("th button", has_text=re.compile(r"\bapi$")))
        ml_row = page.locator("#workspaces-body > tr", has=page.locator("th button", has_text=re.compile(r"\bml-training$")))
        restart = api_row.get_by_role("button", name="Restart", exact=True)
        await expect(restart).to_be_visible()
        await restart.focus()
        await expect(restart).to_be_focused()
        # Change another workspace behind the page's back, as a second user would.
        status = await page.evaluate("""fetch('/api/v1/workspaces/ml-training/scale', {
            method: 'POST', headers: {'Content-Type': 'application/json', 'X-Requested-With': 'podforge'},
            body: JSON.stringify({replicas: 2})}).then(r => r.status)""")
        assert status == 200, status
        await expect(ml_row).to_contain_text("of 2 ready", timeout=20000)   # the table was rebuilt
        focused = await page.evaluate("document.activeElement && document.activeElement.dataset.focusKey")
        assert focused == "ws:api:restart", focused
        ok("keyboard focus stays on its button when a background refresh rebuilds the table")

        # --- sign out
        await page.click("#logout")
        await page.wait_for_selector("#view-login:not([hidden])")
        status = await page.evaluate("fetch('/api/v1/workspaces').then(r => r.status)")
        assert status == 401, status
        ok("signed out; the API answers 401 again")
        await browser.close()
    # Failed requests the test provokes on purpose (400/401/409) are logged by
    # the browser as console errors; anything else is a real problem.
    unexpected = [p for p in problems if "status of 4" not in p]
    if unexpected:
        print("unexpected console output:", json.dumps(unexpected, indent=1))
        return 1
    print(f"{len(steps)} checks passed, no console errors")
    return 0


if __name__ == "__main__":
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--screenshots", metavar="DIR", help="save screenshots of the main views")
    args = ap.parse_args()
    if args.screenshots:
        SHOTS = args.screenshots
        os.makedirs(SHOTS, exist_ok=True)
    port = free_port()
    stack = start_devstack(port)
    try:
        code = asyncio.run(main(f"http://127.0.0.1:{port}"))
    finally:
        stack.terminate()
    sys.exit(code)
