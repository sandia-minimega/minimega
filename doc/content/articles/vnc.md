---
description: Record and play back the display, keyboard, and mouse of a VM over VNC, and copy text to a VM.
---

# VNC

minimega can record what a user does at the console of a KVM VM, and what the
VM displays. It can play keyboard and mouse recordings back into any VM. The
same machinery types strings, clicks on items after they appear on screen, and
runs fleets of "users" with vncdrone.

All of this needs KVM VMs, because containers and Android VMs have no VNC
console. To watch a console interactively, see [miniweb](miniweb.md).

## How it works

For every KVM VM except a bare-metal VM, minimega listens on a TCP port on the
host that runs the VM. minimega proxies that port, the `vnc_port` column of
`vm info`, to the VNC socket of QEMU. Every keystroke and mouse event passes
through this proxy, so minimega can record input without an agent in the guest.

minimega writes recordings on the host where the VM runs, and resolves relative
filenames against the `-filepath` directory of that host (`/tmp/minimega/files`
by default). It records only input that goes through the proxy, not a viewer
that connects directly to the UNIX socket of QEMU.

## Recording

When you kill or flush a VM, or when the guest shuts down, minimega stops all
recordings of that VM and closes their files.

Recording and playback work for Linux and Windows guests, and a playback types
the expected characters only on a guest with a US keyboard layout (see
[Keyboard layout](#keyboard-layout)).

### Keyboard and mouse

```minimega title="vnc3.mm"
--8<-- "articles/vnc/vnc3.mm"
```

[Download this example](vnc/vnc3.mm){ download="vnc3.mm" }

Interact with the VM through miniweb. Then stop the recording:

```minimega title="vnc4.mm"
--8<-- "articles/vnc/vnc4.mm"
```

[Download this example](vnc/vnc4.mm){ download="vnc4.mm" }

The file is plain text, one event per line:

```text
<delay>:PointerEvent,<button mask>,<x>,<y>
<delay>:KeyEvent,<pressed>,<key>
```

| Field | Meaning |
|---|---|
| `<delay>` | Time to wait before the event, counted from the previous event, in integer nanoseconds. The playback parser also accepts a Go duration such as `5s`. |
| `<button mask>` | Button mask of the RFB protocol ([RFC 6143 §7.5.5](https://www.rfc-editor.org/rfc/rfc6143.html#section-7.5.5)). `0` is a plain move. |
| `<x>`, `<y>` | Pixels from the top-left corner. |
| `<pressed>` | `true` for press and `false` for release. |
| `<key>` | X11 keysym name. A letter or a digit is itself. Everything else has a name like `Return`, `space`, or `Shift_L` (see [Keys and keysyms](#keys-and-keysyms)). |

The button mask has these bits:

| Bits | Values | Meaning |
|---|---|---|
| 0 | `1` | Left button |
| 1 | `2` | Middle button |
| 2 | `4` | Right button |
| 3 and 4 | `8`, `16` | Scroll up and down |
| 5 and 6 | `32`, `64` | Scroll left and right |
| 7 and 8 | `128`, `256` | Back and Forward buttons |

The mask has 9 bits, so its maximum value is `511`.

Some clients, such as noVNC, send QEMU extended key events. These events
contain a keysym and the physical position of the key (the scancode).
minimega records each extended key event as a `KeyEvent` line with its keysym.
The recording does not keep the scancode. minimega does not record key events
with keysym 0.

When a VNC client disconnects, QEMU releases every key that is down, and
minimega records the release of each of these keys.

A click and someone typing `foo` look like this:

```text
178759303:PointerEvent,0,606,44
130044895:PointerEvent,1,606,44
97711488:PointerEvent,0,606,44
578412037:KeyEvent,true,f
8141459:KeyEvent,false,f
111708110:KeyEvent,true,o
10379962:KeyEvent,false,o
69607950:KeyEvent,true,o
102641640:KeyEvent,false,o
```

Lines that begin with `#:` are comments. The playback logs them at the `info`
level, so `#: logging in` is a useful progress marker.

### Framebuffer

Framebuffer recording captures what the VM displays, at up to ten frames per
second, without anyone connected to the console:

```minimega title="vnc1.mm"
--8<-- "articles/vnc/vnc1.mm"
```

[Download this example](vnc/vnc1.mm){ download="vnc1.mm" }

```minimega title="vnc2.mm"
--8<-- "articles/vnc/vnc2.mm"
```

[Download this example](vnc/vnc2.mm){ download="vnc2.mm" }

The `stop` command ends the recording at once. The file is then a complete
gzip stream. When you stop a running or paused recording, or when its VM exits,
the file ends with an empty update at the stop time, or at the pause time for a
paused recording.

To limit the size of the file, add `maxsize=<size>` after the file name, in
bytes or with a K, M, or G suffix:

```minimega
vnc record fb desktop recording.fb maxsize=1G
```

When the file reaches the limit, minimega completes the file and lists the
recording with the time `FULL` until you stop it. The file can exceed the
limit by one screen update.

An `.fb` file is not a video. Use `rfbplay` to view or transcode it.

minimega records the full screen at the start and every ten seconds, and only
the parts that change between them. If the guest changes its screen size, the
recording continues at the new size.

### Pausing

To pause a recording and continue it in the same file, give `kb` or `fb` and
the VM name:

```minimega
vnc pause fb desktop
vnc continue fb desktop
```

The file does not contain the paused time. When you pause or stop a keyboard
and mouse recording, minimega releases each key and mouse button that is down
in the file, so that a playback leaves no key or button pressed. When you
continue the recording, minimega presses again each key that is still down. A
framebuffer recording continues with a full screen.

### Listing and clearing

`vnc` with no arguments lists active recordings and playbacks across the
namespace. `clear vnc` stops all of them.

```text
minimega$ vnc
host | name    | type        | time                    | filename
mm1  | desktop | record kb   | 42.103856214s           | /tmp/minimega/files/recording.kb
mm1  | kiosk   | playback kb | 35.991204377s remaining | /tmp/minimega/files/login.kb
```

For a recording, the `time` column shows the recorded time without pauses, or
one of these states:

| State | Meaning |
|---|---|
| `PAUSED` | The recording is paused. |
| `FULL` | The file reached its `maxsize`. |
| `ENDED` | A framebuffer recording ended by itself: its VNC connection ended, for example because another client took exclusive access, or minimega could not read from the server or write the file. |

The file of a `FULL` or `ENDED` recording is complete, unless a write to it
failed. `vnc stop` then returns the error. Stop the recording to remove it from
the list.

## Playback

You can play a recording into any KVM VM whose screen layout matches well
enough for the coordinates to make sense:

```minimega title="vnc5.mm"
--8<-- "articles/vnc/vnc5.mm"
```

[Download this example](vnc/vnc5.mm){ download="vnc5.mm" }

Playback sends classic key events with keysyms. QEMU translates these keysyms
with its default `en-us` keymap. Thus, a recording made on a guest with a
different keyboard layout can replay differently from how it was typed. See
[Keyboard layout](#keyboard-layout).

Playback cannot send the Back and Forward mouse buttons. It removes them from
the button mask and logs one warning for each playback. A playback stops when
its VNC connection to the VM ends, for example when the VM is killed.

You can watch, and interfere with, a playback through miniweb. Only one
playback runs per VM at a time. These commands control it:

```minimega title="vnc6.mm"
--8<-- "articles/vnc/vnc6.mm"
```

[Download this example](vnc/vnc6.mm){ download="vnc6.mm" }

```minimega title="vnc7.mm"
--8<-- "articles/vnc/vnc7.mm"
```

[Download this example](vnc/vnc7.mm){ download="vnc7.mm" }

```minimega title="vnc8.mm"
--8<-- "articles/vnc/vnc8.mm"
```

[Download this example](vnc/vnc8.mm){ download="vnc8.mm" }

```minimega title="vnc9.mm"
--8<-- "articles/vnc/vnc9.mm"
```

[Download this example](vnc/vnc9.mm){ download="vnc9.mm" }

```minimega title="vnc10.mm"
--8<-- "articles/vnc/vnc10.mm"
```

[Download this example](vnc/vnc10.mm){ download="vnc10.mm" }

### Targeting several VMs

Every playback command takes the same VM targets as `vm start`: a name, a
comma-separated list, a range or `all`.

```minimega
vnc play client[1-10] login.kb
vnc pause client1,client2
vnc stop all
```

### Typing and injecting events

`vnc type` types a string into a VM and handles Shift for you. `vnc inject`
sends one event in the recording format without the delay.

```minimega title="vnc11.mm"
--8<-- "articles/vnc/vnc11.mm"
```

[Download this example](vnc/vnc11.mm){ download="vnc11.mm" }

`vnc type` joins its arguments with one space, so this types `hello world`:

```minimega title="vnc13.mm"
--8<-- "articles/vnc/vnc13.mm"
```

[Download this example](vnc/vnc13.mm){ download="vnc13.mm" }

These rules apply to `vnc type` and to pasted text:

| Topic | Rule |
|---|---|
| Characters | minimega sends each character as key events, with a 10 ms delay before each event. It types only printable ASCII characters, Tab, and Enter. It skips all other characters and logs one warning with the number of skipped characters. |
| Speed | minimega types approximately 50 characters each second. Characters that need Shift take two times longer, so minimega types approximately 25 of them each second. Keys that you type during this time mix with the typed text. |
| Length | One `vnc type` or paste can have a maximum of 65,536 characters. Longer text fails with an error. |
| Queue | For each VM, a maximum of 8 texts can wait. When 8 texts wait, a new text fails with a "paste queue full" error. minimega types the text for one VM in order. A new `vnc type` or paste waits until the previous text is typed. |
| Playback | While a `vnc play` playback runs on the VM, `vnc type` fails with an "already playing" error. Also, `vnc play` fails while minimega types text on the VM. |
| Stop | `vnc stop` stops the text that minimega is typing and removes the text that waits. A VM kill, a flush, or a guest shutdown also stops and removes this text. |

### LoadFile

A `LoadFile` event plays another file to completion and then resumes the
current file. A relative path is relative to the directory of the current file,
or to the files directory (`-filepath`) for an injected event. If no playback
runs, an injected event starts a playback.

```text
10000000000:LoadFile,reboot_windows.kb
```

```minimega title="vnc12.mm"
--8<-- "articles/vnc/vnc12.mm"
```

[Download this example](vnc/vnc12.mm){ download="vnc12.mm" }

### WaitForIt and ClickIt

`WaitForIt` pauses the playback until a template image appears on the screen
of the VM. If the timeout passes first, `WaitForIt` fails the playback.
`ClickIt` does the same and then clicks the left button at the center of the
match. minimega also accepts `ClickItEvent` as a different name for `ClickIt`.

The image can be a PNG or JPEG file, or the base64 encoding of the image
inline. minimega first tries to open the value as a file. If that fails,
minimega decodes the value as a base64 image. A relative file path is relative
to the working directory of minimega, not to the playback file.

```text
1000:WaitForIt,10s,/tmp/minimega/files/login-button.png
1000:ClickItEvent,30s,/tmp/minimega/files/ok-button.png
```

The template must be a pixel-accurate crop taken at the same resolution and
color depth, so take it from a `vm screenshot` of the same VM.

## Copy and paste

A VNC client can send clipboard text to a VM. The
`vm config bidirectional-copy-paste` setting of the VM selects how minimega
uses this text:

- `false` (the default): minimega types the clipboard text as key events, with
  the same rules as `vnc type`. minimega decodes the text as Latin-1, because
  clients send it in that encoding. Text does not go from the VM to the client.
- `true`: minimega sends the clipboard text to QEMU. The QEMU `qemu-vdagent`
  device and `spice-vdagent` in the guest copy UTF-8 text in both directions.

## Keyboard layout

minimega does not give QEMU a keyboard layout (the `-k` option). Clients
such as noVNC send QEMU extended key events, which contain the physical key
position. The guest keyboard layout then decides the character, as with a
physical keyboard. Thus, non-US layouts, AltGr, and dead keys work when the
guest layout matches your keyboard.

!!! note "Changed in 3.4"
    In 3.4, minimega stopped adding `-k en-us` to the QEMU command line. Before
    3.4, QEMU translated keysyms with the US layout.

If your keyboard layout is different from the guest layout, the guest uses the
key position, not the key label. For example, with a German keyboard on a US
guest, the key labeled Z types y, and AltGr+Q does not type @. To type the
characters on your keys, set the guest layout to match your keyboard. To make
QEMU translate keysyms instead, add the QEMU option with
`vm config qemu-append -k en-us`.

Recordings, `vnc play`, `vnc type`, and pastes send classic key events with
keysyms. QEMU changes each keysym to a US key position with its default `en-us`
keymap. Thus, these features type the expected characters only on guests with
a US keyboard layout.

## Connection limit

QEMU allows 32 shared VNC clients for each VM. When 32 clients are connected,
QEMU closes each new connection. Each viewer, recording, playback, and paste
opens its own connection, so each one counts toward the limit.

## Framebuffer playback with rfbplay

`rfbplay` ships with minimega and has two forms. Its `-port` flag (default
9004) applies only to the directory form:

```text
rfbplay [OPTION] <directory>
rfbplay [OPTION] <input.fb> <output>
```

### In a browser

Point `rfbplay` at a directory of `.fb` files and browse to port 9004.
`rfbplay` streams the file that you open as motion JPEG, which Firefox plays
natively and Chrome does not. To start part-way through, add `?offset=5m` to
the URL of a file.

```bash
rfbplay /tmp/minimega/files
```

### Transcoding to video

With an input file and an output file, `rfbplay` runs `ffmpeg` against the
recording, so `ffmpeg` must be on the `PATH`. The output format follows the
extension:

```bash
rfbplay recording.fb recording.mp4
```

`rfbplay` feeds the recording to `ffmpeg` at its original rate, so an hour of
recording takes an hour to transcode.

## Scripting cookbook

Recordings are text, so the fastest way to build an automated session is to
record the hard parts and generate the rest.

### Keys and keysyms

Key names come from X11's `keysymdef.h`. Names are case sensitive. These are
the names that you use most:

```text
space BackSpace Tab Return Escape Delete Insert Home End
Left Right Up Down Page_Up Page_Down F1 ... F12
Shift_L Control_L Alt_L Super_L Caps_Lock
minus equal bracketleft bracketright semicolon apostrophe grave
backslash comma period slash
exclam at numbersign dollar percent asciicircum ampersand asterisk
parenleft parenright underscore plus braceleft braceright bar
colon quotedbl less greater question asciitilde
```

A digit or a letter is its own name (`a`, `A`, `7`). Uppercase letters and the
symbols in the last three lines above need Shift on a US keyboard. Wrap each of
these keys in a `Shift_L` press and release, as `vnc type` does automatically.
Otherwise, the guest sees the unshifted key:

```text
50000000:KeyEvent,true,Shift_L
50000000:KeyEvent,true,colon
50000000:KeyEvent,false,colon
50000000:KeyEvent,false,Shift_L
```

Every press needs a matching release. Chords are presses in order and releases
in reverse:

```text
50000000:KeyEvent,true,Alt_L
50000000:KeyEvent,true,F4
50000000:KeyEvent,false,F4
50000000:KeyEvent,false,Alt_L
```

### Typing a string from a script

To assemble a `.kb` file, generate the events:

```python title="genkeys.py"
#!/usr/bin/env python3
"""Emit KeyEvents that type a string: genkeys.py 'P@ss w0rd' >> session.kb"""
import sys

NAMES = {" ": "space", ".": "period", ",": "comma", "/": "slash",
         "\\": "backslash", "-": "minus", "=": "equal", ";": "semicolon",
         "'": "apostrophe", "[": "bracketleft", "]": "bracketright",
         "`": "grave", "\n": "Return", "\t": "Tab"}
SHIFTED = {"!": "exclam", "@": "at", "#": "numbersign", "$": "dollar",
           "%": "percent", "^": "asciicircum", "&": "ampersand",
           "*": "asterisk", "(": "parenleft", ")": "parenright",
           "_": "underscore", "+": "plus", "{": "braceleft", "}": "braceright",
           "|": "bar", ":": "colon", '"': "quotedbl", "<": "less",
           ">": "greater", "?": "question", "~": "asciitilde"}
DELAY = 50_000_000  # 50 ms between events

def events(text):
    for c in text:
        shift = c.isupper() or c in SHIFTED
        name = SHIFTED.get(c) or NAMES.get(c, c)
        if shift:
            yield f"{DELAY}:KeyEvent,true,Shift_L"
        yield f"{DELAY}:KeyEvent,true,{name}"
        yield f"{DELAY}:KeyEvent,false,{name}"
        if shift:
            yield f"{DELAY}:KeyEvent,false,Shift_L"

print("\n".join(events(sys.argv[1])))
```

### Mouse events and waits

Surround a click with plain moves. The guest cursor is then in place before the
button goes down, and the last move releases the button:

```text
50000000:PointerEvent,0,100,669
50000000:PointerEvent,1,100,669
50000000:PointerEvent,0,100,669
```

There is no wait event. Instead, use a pointer event with no buttons at the
current position and a long delay:

```text
#: wait ten seconds for the desktop
10000000000:PointerEvent,0,0,0
```

### Replacing mouse movement with a single wait

A recorded session is mostly cursor movement. This script collapses each run of
button-less moves into one move to the final position, with the combined delay
before it.

```python title="shrink.py"
#!/usr/bin/env python3
"""Merge runs of mouse movement in a recording: shrink.py in.kb > out.kb"""
import sys

wait, last = 0, "0,0"
for line in open(sys.argv[1]):
    line = line.rstrip("\n")
    delay, _, event = line.partition(":")
    if event.startswith("PointerEvent,0,"):
        wait += int(delay)
        last = event.split(",", 2)[2]
        continue
    if wait:
        print(f"{wait}:PointerEvent,0,{last}")
        wait = 0
    print(line)
if wait:
    print(f"{wait}:PointerEvent,0,{last}")
```

### Finding coordinates

Record yourself clicking the target once and read the `PointerEvent` line. You
can also save the framebuffer of the VM at full size, and then measure
coordinates on it or crop a template from it:

```minimega
vm screenshot desktop file /tmp/minimega/files/desktop.png
```

### Template matching outside minimega

To run the same check as `WaitForIt` from your own tooling, use `matchTemplate`
of OpenCV on a `vm screenshot`. Install `python3-opencv` on the host.

```python title="match.py"
#!/usr/bin/env python3
"""Locate a template in a screenshot: match.py screen.png button.png"""
import sys
import cv2

screen = cv2.imread(sys.argv[1])
template = cv2.imread(sys.argv[2])
result = cv2.matchTemplate(screen, template, cv2.TM_CCOEFF_NORMED)
_, score, _, (x, y) = cv2.minMaxLoc(result)
if score < 0.8:
    sys.exit("not found")
h, w = template.shape[:2]
print(f"{x + w // 2},{y + h // 2}")
```

The printed center is the value that you put in a `PointerEvent`.

### Bulk transcoding

Transcodes do not share a port, so you can run several at once:

```python title="transcode.py"
#!/usr/bin/env python3
"""Transcode every .fb under a directory to mp4, four at a time: transcode.py fb/ out/"""
import pathlib
import subprocess
import sys
from concurrent.futures import ThreadPoolExecutor

src, dst = pathlib.Path(sys.argv[1]), pathlib.Path(sys.argv[2])

def transcode(fb):
    out = dst / fb.relative_to(src).with_suffix(".mp4")
    out.parent.mkdir(parents=True, exist_ok=True)
    subprocess.run(["rfbplay", str(fb), str(out)], check=True)

with ThreadPoolExecutor(max_workers=4) as pool:
    for fb in sorted(src.rglob("*.fb")):
        pool.submit(transcode, fb)
```

### Keeping only the interesting parts of a video

This script samples a frame every ten seconds, keeps the ten-second spans where
the screen changed, stamps each span with its offset, and joins them. It needs
`python3-opencv` and an `ffmpeg` built with the `drawtext` filter.

```python title="motion.py"
#!/usr/bin/env python3
"""Keep only the spans of a video where the screen changes: motion.py in.mp4 out.mp4"""
import pathlib
import subprocess
import sys
import tempfile
import cv2

src, dst = sys.argv[1], sys.argv[2]
work = pathlib.Path(tempfile.mkdtemp())
ff = ["ffmpeg", "-loglevel", "error"]

subprocess.run(ff + ["-i", src, "-vf", "fps=1/10", str(work / "%05d.png")], check=True)
frames = sorted(work.glob("*.png"))
clips = []
for i in range(len(frames) - 1):
    a, b = cv2.imread(str(frames[i])), cv2.imread(str(frames[i + 1]))
    _, score, _, _ = cv2.minMaxLoc(cv2.matchTemplate(b, a, cv2.TM_CCOEFF_NORMED))
    if score < 0.99:
        clip = work / f"clip{i:05d}.mp4"
        subprocess.run(ff + ["-ss", str(i * 10), "-t", "10", "-i", src, "-vf",
                             f"drawtext=text='{i * 10}s':fontsize=20:fontcolor=red:x=10:y=0",
                             str(clip)], check=True)
        clips.append(clip)

(work / "list.txt").write_text("".join(f"file '{c}'\n" for c in clips))
subprocess.run(ff + ["-f", "concat", "-safe", "0", "-i", str(work / "list.txt"),
                     "-c", "copy", dst], check=True)
```

## Simulated users with vncdrone

vncdrone keeps a population of VMs busy by playing recordings into them at
random. Run it on a host in the mesh with the matching `-base` (default
`/tmp/minimega`). Give `-recordings` the absolute path of a directory of `.kb`
files, with a trailing slash:

```bash
vncdrone -recordings /home/user/recordings/
```

Without the slash, vncdrone looks one directory too high. File names must have
exactly three fields:

```text
<vm prefix>_<pre|run|post>_<name>.kb
```

The prefix selects VMs by name prefix (`win_pre_login.kb` plays on `win1`
and `winserver`, not `nowin`). The middle field puts the file in one of three
groups, which vncdrone plays in the cycle pre, run, post, pre. Typically, one
`pre` file logs in, several `run` files do work in any order, and one `post`
file logs out.

Every ten seconds, vncdrone starts a randomly chosen file from the current
group on each idle VM with `vnc play`. After each file, it has a one in ten
chance of moving to the next group. A group with only one `pre` or `post` file
is an exception: the drone always moves on after that file.

## See also

- [miniweb](miniweb.md)
- [VM lifecycle](vm-lifecycle.md)
- [Command and Control (cc)](cc.md)
- References:
    - [`vnc`](../reference/minimega.md#vnc)
    - [`clear vnc`](../reference/minimega.md#clear-vnc)
    - [`vm screenshot`](../reference/minimega.md#vm-screenshot)
