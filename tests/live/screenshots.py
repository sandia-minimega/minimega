#!/usr/bin/env python3
# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains
# certain rights in this software.
"""Make the miniweb screenshots of the documentation.

Usage: tests/live/screenshots.py <miniweb URL> <output directory>

The router sandwich of chapter 5 of the training course must run in the
namespace "sandwich", and miniweb must run with -console. The images are named
as in doc/content/articles/miniweb/ (mw_*.png) and
doc/content/training/miniclass/images/ (05-*.png).

The script waits for the content of each page. If a page shows an error, or its
content does not appear in time, the script saves the page as error.png and
fails.

Requirements: Python 3 and Google Chrome or Chromium (LIVE_CHROME sets the path
of a browser that is not in PATH). The script drives the browser with the
Chrome DevTools protocol over a pipe, so it needs no package and opens no port.
"""

import base64
import contextlib
import json
import os
import pathlib
import re
import select
import shutil
import subprocess
import sys
import tempfile
import time

BROWSERS = ("google-chrome", "google-chrome-stable", "chromium", "chromium-browser")
# seconds: the first page waits for the guests to boot
BOOT_TIMEOUT = 300
PAGE_TIMEOUT = 60
# a reply from the browser
REPLY_TIMEOUT = 30

# CSS pixels and the scale of the images. The window is taller than the miniweb
# pages, so they have no scroll bar. An image ends where its page ends.
PAGE_SIZE = (1280, 1200, 1.5)
CONSOLE_SIZE = (800, 480, 2)

# JavaScript expressions for what a page shows. A table, a grid of tiles, the
# graph, and the terminal each give one line of text per item.
TABLE = """[...document.querySelectorAll("table.dataTable tbody tr")]
    .map(row => row.innerText.replace(/\\s+/g, " ").trim()).join("\\n")"""

TILES = """[...document.querySelectorAll("#screenshots-list .thumbnail")]
    .filter(tile => {
        const img = tile.querySelector("img");
        return img.src.startsWith("data:image/png") && img.complete && img.naturalWidth;
    })
    .map(tile => tile.innerText.replace(/\\s+/g, " ").trim()).join("\\n")"""

GRAPH = """(() => {
    const nodes = grapher.graph.nodes.filter(n => n.machines.length);
    const settled = nodes.length && !grapher.d3force.alpha();
    const shown = getComputedStyle(grapher.instance.canvas).opacity == 1;
    return settled && shown ? nodes.map(n => n.id).join("\\n") : "";
})()"""

# the page position of a VLAN's node
GRAPH_NODE = """(() => {
    const node = grapher.graph.nodes.find(n => n.id.startsWith("VLAN-net_left"));
    const at = grapher.instance.getDisplayPosition(node.x, node.y);
    const box = grapher.instance.canvas.getBoundingClientRect();
    return [box.x + at.x, box.y + at.y];
})()"""

SIDEBAR = """document.querySelector("#node-data").innerText.replace(/\\s+/g, " ")"""

TERMINAL = """[...document.querySelectorAll(".xterm-rows > div")]
    .map(row => row.textContent.replace(/\\u00a0/g, " ").trimEnd())
    .join("\\n").trimEnd()"""

# The pixels of the VM screen: how many are lit, and how many changed since the
# last look and since the script typed. A noVNC status message takes priority.
SCREEN = """(() => {
    const status = document.querySelector("#noVNC_status");
    const canvas = document.querySelector("#noVNC_container canvas");
    if (status.classList.contains("noVNC_open")) {
        return {status: status.innerText};
    }
    if (!canvas || !document.documentElement.classList.contains("noVNC_connected")) {
        return {status: "not connected"};
    }
    const now = new Uint32Array(canvas.getContext("2d")
        .getImageData(0, 0, canvas.width, canvas.height).data.buffer);
    const diff = old => old && old.length == now.length
        ? now.reduce((n, p, i) => n + (p != old[i]), 0) : now.length;
    const res = {
        lit: now.reduce((n, p) => n + ((p & 0xffffff) != 0), 0),
        moved: diff(window.lastScreen),
        typed: diff(window.typedScreen),
    };
    window.lastScreen = now;
    return res;
})()"""


class Failure(Exception):
    """A page or the browser does not do what the images need."""


class Browser:
    """A headless browser and its current page."""

    def __init__(self, path, profile):
        command_r, command_w = os.pipe()
        event_r, event_w = os.pipe()
        args = [
            path,
            "--headless",
            "--remote-debugging-pipe",
            f"--user-data-dir={profile}",
            "--no-first-run",
            "--disable-background-networking",
        ]
        if os.geteuid() == 0:
            # the sandbox does not start as root; the browser opens only miniweb
            args.append("--no-sandbox")

        def pipes():
            # the browser reads commands from descriptor 3 and writes to 4
            os.dup2(command_r, 3)
            os.dup2(event_w, 4)

        self.log = pathlib.Path(profile, "browser.log")
        with self.log.open("wb") as log:
            self.process = subprocess.Popen(
                args,
                stdin=subprocess.DEVNULL,
                stdout=log,
                stderr=log,
                pass_fds=(3, 4),
                preexec_fn=pipes,
            )
        os.close(command_r)
        os.close(event_w)
        self.commands = command_w
        self.events = event_r
        self.buffer = b""
        self.last_id = 0
        self.session = None

    def close(self):
        self.process.terminate()
        try:
            self.process.wait(10)
        except subprocess.TimeoutExpired:
            self.process.kill()
            self.process.wait()

    def ended(self):
        log = self.log.read_text(errors="replace")
        return Failure(f"the browser exited (status {self.process.wait()}):\n{log}")

    def read(self, deadline):
        """Return the next message from the browser."""
        while b"\0" not in self.buffer:
            wait = max(0, deadline - time.monotonic())
            if not select.select([self.events], [], [], wait)[0]:
                raise Failure("the browser did not answer")
            data = os.read(self.events, 1 << 20)
            if not data:
                raise self.ended()
            self.buffer += data
        message, self.buffer = self.buffer.split(b"\0", 1)
        return json.loads(message)

    def send(self, method, **params):
        self.last_id += 1
        command = {"id": self.last_id, "method": method, "params": params}
        if self.session:
            command["sessionId"] = self.session
        try:
            os.write(self.commands, json.dumps(command).encode() + b"\0")
        except BrokenPipeError:
            raise self.ended() from None

    def call(self, method, **params):
        """Send a protocol command and return its result."""
        self.send(method, **params)
        deadline = time.monotonic() + REPLY_TIMEOUT
        while True:
            message = self.read(deadline)
            # miniweb shows a minimega error in an alert, which blocks the page
            if message.get("method") == "Page.javascriptDialogOpening":
                self.send("Page.handleJavaScriptDialog", accept=True)
                raise Failure(f"the page shows: {message['params']['message']}")
            if message.get("id") != self.last_id:
                continue
            if "error" in message:
                raise Failure(f"{method}: {message['error']['message']}")
            return message["result"]

    def open(self, url, size):
        """Open a URL in a new page that shares no storage with other pages."""
        self.session = None
        context = self.call("Target.createBrowserContext")["browserContextId"]
        target = self.call(
            "Target.createTarget", url="about:blank", browserContextId=context
        )["targetId"]
        self.session = self.call(
            "Target.attachToTarget", targetId=target, flatten=True
        )["sessionId"]
        self.call("Page.enable")
        self.call("Emulation.setFocusEmulationEnabled", enabled=True)
        width, height, scale = size
        self.call(
            "Emulation.setDeviceMetricsOverride",
            width=width,
            height=height,
            deviceScaleFactor=scale,
            mobile=False,
        )

        error = self.call("Page.navigate", url=url).get("errorText")
        if error:
            raise Failure(error)
        self.wait('document.readyState == "complete"', bool)
        status = self.evaluate(
            'performance.getEntriesByType("navigation")[0].responseStatus'
        )
        if status != 200:
            text = self.evaluate("document.body.innerText")
            raise Failure(f"HTTP status {status}: {text.strip()}")

    def evaluate(self, expression):
        """Return the value of a JavaScript expression."""
        result = self.call(
            "Runtime.evaluate", expression=expression, returnByValue=True
        )
        if "exceptionDetails" in result:
            details = result["exceptionDetails"]
            raise Failure(details.get("exception", details).get("description", details))
        return result["result"].get("value")

    def wait(self, expression, ready, timeout=PAGE_TIMEOUT, interval=0.5):
        """Wait until ready() accepts the value of a JavaScript expression."""
        deadline = time.monotonic() + timeout
        while True:
            value = self.evaluate(expression)
            if ready(value):
                return value
            if time.monotonic() > deadline:
                raise Failure(f"not ready after {timeout} s, the page has:\n{value}")
            time.sleep(interval)

    def wait_text(self, expression, *patterns, timeout=PAGE_TIMEOUT):
        """Wait until the text of an expression matches each pattern."""

        def ready(text):
            return all(re.search(p, text, re.MULTILINE) for p in patterns)

        return self.wait(expression, ready, timeout)

    def click(self, x, y):
        self.call("Input.dispatchMouseEvent", type="mouseMoved", x=x, y=y)
        for event in ("mousePressed", "mouseReleased"):
            self.call(
                "Input.dispatchMouseEvent",
                type=event,
                x=x,
                y=y,
                button="left",
                clickCount=1,
            )

    def click_on(self, selector):
        """Click on the center of the visible part of an element."""
        x, y = self.evaluate(
            f"""(() => {{
                const element = document.querySelector("{selector}");
                const box = element.getBoundingClientRect();
                const left = Math.max(box.left, 0);
                return [(left + box.right) / 2, box.y + box.height / 2];
            }})()"""
        )
        self.click(x, y)

    def type_line(self, text):
        """Type a line of text and Enter."""
        keys = [{"key": c, "text": c} for c in text]
        keys.append({"key": "Enter", "text": "\r", "windowsVirtualKeyCode": 13})
        for key in keys:
            self.call("Input.dispatchKeyEvent", type="keyDown", **key)
            self.call("Input.dispatchKeyEvent", type="keyUp", **key)

    def save(self, *paths):
        """Save an image of the page, from its top to the end of its body."""
        width, height = self.evaluate(
            "[innerWidth, document.body.getBoundingClientRect().height || innerHeight]"
        )
        data = self.call(
            "Page.captureScreenshot",
            clip={"x": 0, "y": 0, "width": width, "height": height, "scale": 1},
            captureBeyondViewport=True,
        )["data"]
        for path in paths:
            path.write_bytes(base64.b64decode(data))


def vm_list(browser):
    browser.wait_text(
        TABLE,
        r" router RUNNING .*\[10\.0\.0\.1, 10\.0\.1\.1\]",
        r" vm-left RUNNING .*\[10\.0\.0\.\d+\]",
        r" vm-right RUNNING .*\[10\.0\.1\.\d+\]",
        timeout=BOOT_TIMEOUT,
    )


def vm_top(browser):
    browser.wait_text(TABLE, r" router \d", r" vm-left \d", r" vm-right \d")


def tiles(browser):
    browser.wait_text(TILES, r"router", r"vm-left", r"vm-right")


def hosts(browser):
    row = r"^\S+ \d+ [\d.]+ [\d.]+ [\d.]+ \d+/\d+.* \d+ days [\d:]+$"
    text = browser.wait_text(TABLE, row)
    # the script and minimega run on the same host
    shown = re.search(r"(\d+) days (\d+):(\d+):(\d+)$", text, re.MULTILINE)
    days, hours, minutes, seconds = map(int, shown.groups())
    uptime = ((days * 24 + hours) * 60 + minutes) * 60 + seconds
    actual = float(pathlib.Path("/proc/uptime").read_text().split()[0])
    if abs(actual - uptime) > 60:
        raise Failure(f"the uptime on the page is {uptime} s, want {actual} s")


def graph(browser):
    browser.wait_text(GRAPH, r"^VLAN-net_left", r"^VLAN-net_right")
    browser.click_on("#center-button")
    browser.click(*browser.evaluate(GRAPH_NODE))
    browser.wait_text(SIDEBAR, r"VLAN net_left ", r"router", r"vm-left")


def files(browser):
    browser.wait_text(
        TABLE, r" miniccc\.kernel ", r" minirouter\.initrd ", r" vm-right\.png "
    )


def namespaces(browser):
    browser.wait_text(TABLE, r"^minimega ", r"^sandwich ")


def vnc(browser):
    def still(screen):
        # a blinking cursor changes a few hundred pixels
        return screen.get("lit", 0) > 2000 and screen["moved"] < 500

    browser.wait(SCREEN, still, interval=1)
    browser.evaluate("window.typedScreen = window.lastScreen; 0")
    browser.type_line("ip addr show eth0")
    browser.wait(SCREEN, lambda s: still(s) and s["typed"] > 5000, interval=1)

    browser.click_on("#noVNC_control_bar_handle")
    browser.wait(
        'document.querySelector("#noVNC_control_bar").getBoundingClientRect().x',
        lambda x: x == 0,
    )


def console(browser):
    prompt = r"\$\Z"
    browser.wait_text(TERMINAL, prompt)
    browser.click_on("#terminal")
    browser.type_line("namespace sandwich vlans")
    browser.wait_text(TERMINAL, r"\| net_left ", r"\| net_right ", prompt)
    browser.type_line("namespace sandwich .columns name,state,vlan,ip vm info")
    browser.wait_text(TERMINAL, r"\| router ", r"\| vm-left ", r"\| vm-right ", prompt)


# the path in miniweb, the images, their size, and what makes the page ready
PAGES = (
    ("/sandwich/vms", ("mw_vmi.png", "05-vm-list.png"), PAGE_SIZE, vm_list),
    ("/sandwich/vms#top", ("mw_vmt.png",), PAGE_SIZE, vm_top),
    ("/sandwich/tilevnc", ("mw_ss.png", "05-screenshots.png"), PAGE_SIZE, tiles),
    ("/sandwich/hosts", ("mw_h.png",), PAGE_SIZE, hosts),
    ("/sandwich/graph", ("mw_g.png",), PAGE_SIZE, graph),
    ("/sandwich/files/", ("mw_f.png",), PAGE_SIZE, files),
    ("/namespaces", ("mw_n.png",), PAGE_SIZE, namespaces),
    ("/sandwich/vm/vm-left/connect/", ("mw_vnc.png",), CONSOLE_SIZE, vnc),
    ("/console", ("mw_c.png",), PAGE_SIZE, console),
)


def main():
    if len(sys.argv) != 3:
        sys.exit(f"usage: {sys.argv[0]} <miniweb URL> <output directory>")
    names = [os.environ["LIVE_CHROME"]] if os.environ.get("LIVE_CHROME") else BROWSERS
    path = next(filter(None, map(shutil.which, names)), None)
    if not path:
        sys.exit(f"no browser found: {', '.join(names)}")

    url = sys.argv[1].rstrip("/")
    out = pathlib.Path(sys.argv[2])
    out.mkdir(parents=True, exist_ok=True)

    with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as profile:
        browser = Browser(path, profile)
        try:
            for page, images, size, ready in PAGES:
                start = time.monotonic()
                try:
                    browser.open(url + page, size)
                    ready(browser)
                    browser.save(*(out / image for image in images))
                except Failure as err:
                    with contextlib.suppress(Failure):
                        browser.save(out / "error.png")
                    sys.exit(f"{page}: {err}")
                print(f"{page}: {', '.join(images)} ({time.monotonic() - start:.0f} s)")
        finally:
            browser.close()


if __name__ == "__main__":
    main()
