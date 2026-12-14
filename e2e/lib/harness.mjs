import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readdirSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

export const REPO_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
export const E2E_STRICT =
  process.env.E2E_STRICT === "1" || process.env.E2E_STRICT === "true";

export const MADE_COOKIES = {
  SID: "sid-made-up",
  HSID: "hsid-made-up",
  SSID: "ssid-made-up",
  APISID: "apisid-made-up",
  SAPISID: "sapisid-made-up",
  OSID: "osid-made-up",
  "__Secure-1PSIDTS": "ts-made-up-1",
};

export const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

export async function until(what, check, timeoutMs = 15000, intervalMs = 80) {
  const deadline = Date.now() + timeoutMs;
  let lastErr = null;
  while (Date.now() <= deadline) {
    try {
      const val = await check();
      if (val) return val;
    } catch (e) {
      lastErr = e;
    }
    await sleep(intervalMs);
  }
  const suffix = lastErr ? ` (last error: ${lastErr.message})` : "";
  throw new Error(`Timed out after ${timeoutMs}ms waiting for ${what}${suffix}`);
}

export function makeTempDir(prefix = "msgprune-e2e-") {
  return mkdtempSync(join(tmpdir(), prefix));
}

export function removeDir(dir) {
  if (!dir) return;
  rmSync(dir, { recursive: true, force: true, maxRetries: 10, retryDelay: 80 });
}

const activeWorkersChildren = new Set();

function registerChildCleanup(proc, dirToRemove = null) {
  const entry = { proc, dirToRemove };
  activeWorkersChildren.add(entry);
  proc.once("close", () => activeWorkersChildren.delete(entry));
  return entry;
}

if (process.env.E2E_TEST_WORKER === "1") {
  const cleanupAndExit = (code) => {
    for (const entry of activeWorkersChildren) {
      try {
        if (entry.proc.exitCode === null) entry.proc.kill("SIGKILL");
      } catch {
        // ignore
      }
      if (entry.dirToRemove) {
        try {
          removeDir(entry.dirToRemove);
        } catch {
          // ignore
        }
      }
    }
    process.exit(code);
  };
  process.on("SIGTERM", () => cleanupAndExit(143));
  process.on("SIGINT", () => cleanupAndExit(130));
}

export function findChrome() {
  const candidates = [
    process.env.CHROME,
    "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
    "/Applications/Chromium.app/Contents/MacOS/Chromium",
    "/usr/bin/google-chrome",
    "/usr/bin/google-chrome-stable",
    "/usr/bin/chromium",
    "/usr/bin/chromium-browser",
  ];
  if (process.platform === "win32") {
    for (const root of [
      process.env.PROGRAMFILES,
      process.env["PROGRAMFILES(X86)"],
      process.env.LOCALAPPDATA,
      process.env.ProgramW6432,
    ]) {
      if (root) {
        candidates.push(join(root, "Google", "Chrome", "Application", "chrome.exe"));
        candidates.push(join(root, "Chromium", "Application", "chrome.exe"));
      }
    }
  }
  const direct = candidates.find((p) => p && existsSync(p));
  if (direct) return direct;
  if (process.platform === "win32") {
    for (const name of ["chrome.exe"]) {
      const r = spawnSync("where.exe", [name], { encoding: "utf8" });
      if (r.status === 0 && r.stdout.trim()) {
        const first = r.stdout.trim().split(/\r?\n/)[0].trim();
        if (first && existsSync(first)) return first;
      }
    }
    return null;
  }
  for (const name of ["google-chrome", "google-chrome-stable", "chromium", "chromium-browser"]) {
    const r = spawnSync("which", [name], { encoding: "utf8" });
    if (r.status === 0 && r.stdout.trim()) return r.stdout.trim();
  }
  return null;
}

export function findPython() {
  for (const cmd of ["python3", "python"]) {
    const res = spawnSync(cmd, ["-c", "import sys; print(sys.version_info[0])"], {
      encoding: "utf8",
      stdio: ["ignore", "pipe", "ignore"],
    });
    if (res.status === 0 && res.stdout.trim() === "3") {
      return cmd;
    }
  }
  return null;
}

export function findGo() {
  const probe = spawnSync("go", ["version"], { stdio: ["ignore", "pipe", "ignore"] });
  if (probe.status === 0) return "go";
  const candidates = [];
  if (process.platform === "win32") {
    const userProfile = process.env.USERPROFILE || process.env.HOME;
    if (userProfile) {
      const sdkDir = join(userProfile, "sdk");
      if (existsSync(sdkDir)) {
        try {
          for (const entry of readdirSync(sdkDir).sort().reverse()) {
            candidates.push(join(sdkDir, entry, "go", "bin", "go.exe"));
            candidates.push(join(sdkDir, entry, "bin", "go.exe"));
          }
        } catch {
          // ignore
        }
      }
    }
    if (process.env.PROGRAMFILES) {
      candidates.push(join(process.env.PROGRAMFILES, "Go", "bin", "go.exe"));
    }
    candidates.push("C:\\Go\\bin\\go.exe");
  } else {
    candidates.push("/usr/local/go/bin/go", "/opt/homebrew/bin/go");
  }
  return candidates.find((p) => p && existsSync(p)) || "go";
}

export function buildMsgpruneBinary(outDir) {
  mkdirSync(outDir, { recursive: true });
  const ext = process.platform === "win32" ? ".exe" : "";
  const binPath = join(outDir, `msgprune${ext}`);
  const goBin = findGo();
  const res = spawnSync(goBin, ["build", "-o", binPath, "./cmd/msgprune"], {
    cwd: REPO_ROOT,
    encoding: "utf8",
  });
  if (res.status !== 0) {
    throw new Error(
      `go build ./cmd/msgprune failed (exit ${res.status}${res.error ? `: ${res.error.message}` : ""}):\n${res.stdout || ""}\n${res.stderr || ""}`
    );
  }
  return binPath;
}

export function getMsgpruneBinary(cleanups) {
  if (process.env.E2E_BIN && existsSync(process.env.E2E_BIN)) {
    return process.env.E2E_BIN;
  }
  const dir = makeTempDir("msgprune-bin-");
  if (Array.isArray(cleanups)) {
    cleanups.push(() => removeDir(dir));
  }
  return buildMsgpruneBinary(dir);
}

export function isolatedEnv(homeDir, extraEnv = {}) {
  const env = { ...process.env };
  if (homeDir) {
    mkdirSync(join(homeDir, ".config"), { recursive: true });
    for (const k of Object.keys(env)) {
      const up = k.toUpperCase();
      if (up === "APPDATA" || up === "LOCALAPPDATA" || up === "HOME" || up === "USERPROFILE") {
        delete env[k];
      }
    }
    const appData = join(homeDir, "AppData", "Roaming");
    const localAppData = join(homeDir, "AppData", "Local");
    mkdirSync(appData, { recursive: true });
    mkdirSync(localAppData, { recursive: true });
    env.HOME = homeDir;
    env.USERPROFILE = homeDir;
    env.XDG_CONFIG_HOME = join(homeDir, ".config");
    env.XDG_DATA_HOME = join(homeDir, ".local", "share");
    env.APPDATA = appData;
    env.LOCALAPPDATA = localAppData;
  }
  for (const [k, v] of Object.entries(extraEnv || {})) {
    if (process.platform === "win32") {
      const up = k.toUpperCase();
      for (const existing of Object.keys(env)) {
        if (existing.toUpperCase() === up && existing !== k) {
          delete env[existing];
        }
      }
    }
    env[k] = v;
  }
  return env;
}

export function runCli(bin, args, opts = {}) {
  const timeoutMs = opts.timeoutMs ?? 30000;
  const env = opts.isolatedHome
    ? isolatedEnv(opts.isolatedHome, opts.env)
    : { ...process.env, ...(opts.env || {}) };
  return new Promise((resolvePromise, rejectPromise) => {
    const proc = spawn(bin, args, {
      cwd: opts.cwd || REPO_ROOT,
      env,
      stdio: [opts.input !== undefined ? "pipe" : "ignore", "pipe", "pipe"],
    });
    let stdout = "";
    let stderr = "";
    let settled = false;
    proc.stdout.on("data", (d) => {
      stdout += d.toString("utf8");
    });
    proc.stderr.on("data", (d) => {
      stderr += d.toString("utf8");
    });
    const timer = setTimeout(() => {
      if (settled) return;
      settled = true;
      proc.kill("SIGKILL");
      rejectPromise(
        new Error(
          `CLI timed out after ${timeoutMs}ms: ${bin} ${args.join(" ")}\nSTDOUT:\n${stdout}\nSTDERR:\n${stderr}`
        )
      );
    }, timeoutMs);
    proc.on("error", (err) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      rejectPromise(err);
    });
    proc.on("close", (code, signal) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      resolvePromise({ code, signal, stdout, stderr });
    });
    if (opts.input !== undefined) {
      proc.stdin.end(opts.input);
    }
  });
}

export function runCliWithPty(bin, args, inputText, opts = {}) {
  const timeoutMs = opts.timeoutMs ?? 20000;
  const env = opts.isolatedHome
    ? isolatedEnv(opts.isolatedHome, opts.env)
    : { ...process.env, ...(opts.env || {}) };
  const pyCmd = findPython();
  if (!pyCmd) {
    throw new Error("Python 3 executable not found for runCliWithPty");
  }
  const pyScript =
    process.platform === "win32"
      ? `
import ctypes, ctypes.wintypes as wt, os, re, subprocess, sys, threading, time

kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)

class COORD(ctypes.Structure):
    _fields_ = [("X", ctypes.c_short), ("Y", ctypes.c_short)]

class STARTUPINFOW(ctypes.Structure):
    _fields_ = [
        ("cb", wt.DWORD), ("lpReserved", wt.LPWSTR), ("lpDesktop", wt.LPWSTR),
        ("lpTitle", wt.LPWSTR), ("dwX", wt.DWORD), ("dwY", wt.DWORD),
        ("dwXSize", wt.DWORD), ("dwYSize", wt.DWORD), ("dwXCountChars", wt.DWORD),
        ("dwYCountChars", wt.DWORD), ("dwFillAttribute", wt.DWORD), ("dwFlags", wt.DWORD),
        ("wShowWindow", wt.WORD), ("cbReserved2", wt.WORD), ("lpReserved2", ctypes.POINTER(ctypes.c_byte)),
        ("hStdInput", wt.HANDLE), ("hStdOutput", wt.HANDLE), ("hStdError", wt.HANDLE),
    ]

class STARTUPINFOEXW(ctypes.Structure):
    _fields_ = [("StartupInfo", STARTUPINFOW), ("lpAttributeList", ctypes.c_void_p)]

class PROCESS_INFORMATION(ctypes.Structure):
    _fields_ = [
        ("hProcess", wt.HANDLE), ("hThread", wt.HANDLE),
        ("dwProcessId", wt.DWORD), ("dwThreadId", wt.DWORD),
    ]

HPCON = ctypes.c_void_p
SIZE_T = ctypes.c_size_t
PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE = 0x00020016
EXTENDED_STARTUPINFO_PRESENT = 0x00080000
STARTF_USESTDHANDLES = 0x00000100
WAIT_OBJECT_0 = 0

kernel32.CreatePipe.argtypes = [ctypes.POINTER(wt.HANDLE), ctypes.POINTER(wt.HANDLE), ctypes.c_void_p, wt.DWORD]
kernel32.CreatePipe.restype = wt.BOOL
kernel32.CreatePseudoConsole.argtypes = [COORD, wt.HANDLE, wt.HANDLE, wt.DWORD, ctypes.POINTER(HPCON)]
kernel32.CreatePseudoConsole.restype = ctypes.c_long
kernel32.ClosePseudoConsole.argtypes = [HPCON]
kernel32.ClosePseudoConsole.restype = None
kernel32.InitializeProcThreadAttributeList.argtypes = [ctypes.c_void_p, wt.DWORD, wt.DWORD, ctypes.POINTER(SIZE_T)]
kernel32.InitializeProcThreadAttributeList.restype = wt.BOOL
kernel32.UpdateProcThreadAttribute.argtypes = [ctypes.c_void_p, wt.DWORD, SIZE_T, ctypes.c_void_p, SIZE_T, ctypes.c_void_p, ctypes.c_void_p]
kernel32.UpdateProcThreadAttribute.restype = wt.BOOL
kernel32.DeleteProcThreadAttributeList.argtypes = [ctypes.c_void_p]
kernel32.DeleteProcThreadAttributeList.restype = None
kernel32.CreateProcessW.argtypes = [
    wt.LPCWSTR, wt.LPWSTR, ctypes.c_void_p, ctypes.c_void_p, wt.BOOL, wt.DWORD,
    ctypes.c_void_p, wt.LPCWSTR, ctypes.POINTER(STARTUPINFOEXW), ctypes.POINTER(PROCESS_INFORMATION)
]
kernel32.CreateProcessW.restype = wt.BOOL
kernel32.ReadFile.argtypes = [wt.HANDLE, ctypes.c_void_p, wt.DWORD, ctypes.POINTER(wt.DWORD), ctypes.c_void_p]
kernel32.ReadFile.restype = wt.BOOL
kernel32.WriteFile.argtypes = [wt.HANDLE, ctypes.c_void_p, wt.DWORD, ctypes.POINTER(wt.DWORD), ctypes.c_void_p]
kernel32.WriteFile.restype = wt.BOOL
kernel32.WaitForSingleObject.argtypes = [wt.HANDLE, wt.DWORD]
kernel32.WaitForSingleObject.restype = wt.DWORD
kernel32.GetExitCodeProcess.argtypes = [wt.HANDLE, ctypes.POINTER(wt.DWORD)]
kernel32.GetExitCodeProcess.restype = wt.BOOL
kernel32.TerminateProcess.argtypes = [wt.HANDLE, wt.UINT]
kernel32.TerminateProcess.restype = wt.BOOL
kernel32.CloseHandle.argtypes = [wt.HANDLE]
kernel32.CloseHandle.restype = wt.BOOL

CUR_FWD_RE = re.compile(rb"\\x1b\\[(\\d*)C")
CUR_POS_RE = re.compile(rb"\\x1b\\[\\d+;\\d+H")
ANSI_RE = re.compile(rb"\\x1b(?:\\[[0-9;?]*[ -/]*[@-~]|\\][^\\x07\\x1b]*(?:\\x07|\\x1b\\\\)|[@-Z\\\\-_])")

def strip_ansi(data):
    data = CUR_FWD_RE.sub(lambda m: b" " * int(m.group(1) or b"1"), data)
    data = CUR_POS_RE.sub(b"\\n", data)
    return ANSI_RE.sub(b"", data)

in_r, in_w = wt.HANDLE(), wt.HANDLE()
out_r, out_w = wt.HANDLE(), wt.HANDLE()
if not kernel32.CreatePipe(ctypes.byref(in_r), ctypes.byref(in_w), None, 0):
    raise ctypes.WinError(ctypes.get_last_error())
if not kernel32.CreatePipe(ctypes.byref(out_r), ctypes.byref(out_w), None, 0):
    raise ctypes.WinError(ctypes.get_last_error())
hpc = HPCON()
hr = kernel32.CreatePseudoConsole(COORD(120, 40), in_r, out_w, 0, ctypes.byref(hpc))
if hr != 0:
    raise OSError(f"CreatePseudoConsole failed: 0x{hr & 0xffffffff:08x}")
kernel32.CloseHandle(in_r)
kernel32.CloseHandle(out_w)

size = SIZE_T(0)
kernel32.InitializeProcThreadAttributeList(None, 1, 0, ctypes.byref(size))
attr_buf = ctypes.create_string_buffer(size.value)
attr_ptr = ctypes.cast(attr_buf, ctypes.c_void_p)
if not kernel32.InitializeProcThreadAttributeList(attr_ptr, 1, 0, ctypes.byref(size)):
    raise ctypes.WinError(ctypes.get_last_error())
if not kernel32.UpdateProcThreadAttribute(
    attr_ptr, 0, PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, hpc, ctypes.sizeof(HPCON), None, None
):
    raise ctypes.WinError(ctypes.get_last_error())

si = STARTUPINFOEXW()
si.StartupInfo.cb = ctypes.sizeof(STARTUPINFOEXW)
si.StartupInfo.dwFlags = STARTF_USESTDHANDLES
si.lpAttributeList = attr_ptr
pi = PROCESS_INFORMATION()
cmdline = ctypes.create_unicode_buffer(subprocess.list2cmdline(sys.argv[1:]))
if not kernel32.CreateProcessW(
    None, cmdline, None, None, False, EXTENDED_STARTUPINFO_PRESENT,
    None, None, ctypes.byref(si), ctypes.byref(pi)
):
    raise ctypes.WinError(ctypes.get_last_error())

chunks = []
lock = threading.Lock()
def reader():
    buf = ctypes.create_string_buffer(4096)
    n = wt.DWORD(0)
    while kernel32.ReadFile(out_r, buf, 4096, ctypes.byref(n), None) and n.value > 0:
        with lock:
            chunks.append(buf.raw[:n.value])

t = threading.Thread(target=reader, daemon=True)
t.start()

input_text = os.environ.get("E2E_PTY_INPUT", "")
payload = input_text.replace("\\r\\n", "\\r").replace("\\n", "\\r").encode("utf-8")
sent = False
deadline = time.monotonic() + float(os.environ.get("E2E_PTY_TIMEOUT", "15"))
while True:
    with lock:
        clean = strip_ansi(b"".join(chunks))
    if not sent and (b"Type 'delete'" in clean or b"cancel:" in clean):
        written = wt.DWORD(0)
        kernel32.WriteFile(in_w, payload, len(payload), ctypes.byref(written), None)
        sent = True
    if kernel32.WaitForSingleObject(pi.hProcess, 50) == WAIT_OBJECT_0:
        break
    if time.monotonic() > deadline:
        kernel32.TerminateProcess(pi.hProcess, 1)
        break

exit_code = wt.DWORD(0)
kernel32.GetExitCodeProcess(pi.hProcess, ctypes.byref(exit_code))
kernel32.ClosePseudoConsole(hpc)
t.join(timeout=2.0)
kernel32.CloseHandle(in_w)
kernel32.CloseHandle(out_r)
kernel32.CloseHandle(pi.hThread)
kernel32.CloseHandle(pi.hProcess)
kernel32.DeleteProcThreadAttributeList(attr_ptr)
with lock:
    raw = strip_ansi(b"".join(chunks))
sys.stdout.buffer.write(raw)
sys.exit(exit_code.value)
`
      : `
import os, pty, select, subprocess, sys, time
bin_path = sys.argv[1]
args = sys.argv[2:]
input_bytes = os.environ.get("E2E_PTY_INPUT", "").encode("utf-8")
master, slave = pty.openpty()
proc = subprocess.Popen([bin_path] + args, stdin=slave, stdout=slave, stderr=slave, close_fds=True)
os.close(slave)
out = bytearray()
sent = False
deadline = time.monotonic() + float(os.environ.get("E2E_PTY_TIMEOUT", "15"))
while True:
    if time.monotonic() > deadline:
        proc.kill()
        break
    rlist, _, _ = select.select([master], [], [], 0.1)
    if master in rlist:
        try:
            chunk = os.read(master, 4096)
            if not chunk:
                break
            out.extend(chunk)
            if not sent and (b"Type 'delete'" in out or b"cancel:" in out):
                os.write(master, input_bytes)
                sent = True
        except OSError:
            break
    if proc.poll() is not None:
        # drain remaining
        while True:
            rlist, _, _ = select.select([master], [], [], 0.05)
            if not rlist:
                break
            try:
                chunk = os.read(master, 4096)
                if not chunk:
                    break
                out.extend(chunk)
            except OSError:
                break
        break
os.close(master)
rc = proc.wait()
sys.stdout.buffer.write(out)
sys.exit(rc)
`;
  const res = spawnSync(pyCmd, ["-c", pyScript, bin, ...args], {
    cwd: opts.cwd || REPO_ROOT,
    env: {
      ...env,
      E2E_PTY_INPUT: inputText,
      E2E_PTY_TIMEOUT: String(timeoutMs / 1000),
    },
    encoding: "utf8",
    timeout: timeoutMs + 2000,
  });
  return {
    code: res.status,
    signal: res.signal,
    output: res.stdout || "",
    stderr: res.stderr || "",
  };
}

export async function startAppServer(bin, args = [], opts = {}) {
  const fullArgs = opts.rawArgs ? args : ["app", "--no-browser", ...args];
  const env = opts.isolatedHome
    ? isolatedEnv(opts.isolatedHome, opts.env)
    : { ...process.env, ...(opts.env || {}) };
  const proc = spawn(bin, fullArgs, {
    cwd: opts.cwd || REPO_ROOT,
    env,
    stdio: ["ignore", "pipe", "pipe"],
  });
  registerChildCleanup(proc);
  let out = "";
  let err = "";
  proc.stdout.on("data", (d) => {
    out += d.toString("utf8");
  });
  proc.stderr.on("data", (d) => {
    err += d.toString("utf8");
  });
  const exitPromise = new Promise((resolveExit) => {
    proc.once("close", (code, signal) => resolveExit({ code, signal }));
  });

  const match = await until(
    "msgprune app startup URL",
    () => {
      if (proc.exitCode !== null) {
        throw new Error(
          `msgprune app exited early (code ${proc.exitCode}):\nSTDOUT:\n${out}\nSTDERR:\n${err}`
        );
      }
      return out.match(/(http:\/\/127\.0\.0\.1:(\d+))\/#k=([0-9a-f]+)/);
    },
    opts.timeoutMs ?? 15000
  );
  const [, baseUrl, portStr, key] = match;

  const stop = async (signal = "SIGTERM") => {
    if (proc.exitCode === null) {
      proc.kill(signal);
      const timer = setTimeout(() => {
        if (proc.exitCode === null) proc.kill("SIGKILL");
      }, 3000);
      const res = await exitPromise;
      clearTimeout(timer);
      return res;
    }
    return exitPromise;
  };

  return {
    proc,
    baseUrl,
    port: Number(portStr),
    key,
    stdout: () => out,
    stderr: () => err,
    exitPromise,
    stop,
    sendSignal: (sig) => proc.kill(sig),
  };
}

export async function apiFetch(baseUrl, key, path, opts = {}) {
  const headers = { ...(opts.headers || {}) };
  if (!opts.omitKey && key) {
    headers["X-Msgprune-Key"] = key;
  }
  let bodyStr;
  if (opts.body !== undefined) {
    headers["Content-Type"] = headers["Content-Type"] || "application/json";
    bodyStr = typeof opts.body === "string" ? opts.body : JSON.stringify(opts.body);
  }
  const url = path.startsWith("http")
    ? path
    : `${baseUrl}${path.startsWith("/") ? path : `/api/${path}`}`;
  const res = await fetch(url, {
    method: opts.method || (bodyStr !== undefined ? "POST" : "GET"),
    headers,
    body: bodyStr,
    redirect: opts.redirect || "manual",
  });
  const text = await res.text();
  let json = null;
  try {
    json = JSON.parse(text);
  } catch {
    // non-JSON response
  }
  return { status: res.status, headers: res.headers, text, json };
}

export function makeCurlPaste(overrides = {}) {
  if (typeof overrides === "string") return overrides;
  const merged = overrides === null ? {} : { ...MADE_COOKIES, ...overrides };
  const cookieHeader = Object.entries(merged)
    .map(([k, v]) => `${k}=${v}`)
    .join("; ");
  return `curl 'https://messages.google.com/web/config?pli=1' -H 'cookie: ${cookieHeader}'`;
}

export function makeFakeSession(dataDir, cookies = MADE_COOKIES) {
  mkdirSync(dataDir, { recursive: true });
  const sessionPath = join(dataDir, "session.json");
  writeFileSync(
    sessionPath,
    JSON.stringify({
      browser: {},
      tachyon_token: "bWFkZS11cA==",
      dest_reg_id: "01000000-0000-0000-0000-000000000000",
      cookies,
    }),
    "utf8"
  );
  return sessionPath;
}

export function makeBrowserCookies(overrides = {}, includeOsid = true) {
  const merged = { ...MADE_COOKIES, ...overrides };
  const list = [
    { name: "SID", value: merged.SID, domain: ".google.com", path: "/" },
    {
      name: "HSID",
      value: merged.HSID,
      domain: ".google.com",
      path: "/",
      httpOnly: true,
    },
    {
      name: "SSID",
      value: merged.SSID,
      domain: ".google.com",
      path: "/",
      httpOnly: true,
      secure: true,
    },
    { name: "APISID", value: merged.APISID, domain: ".google.com", path: "/" },
    {
      name: "SAPISID",
      value: merged.SAPISID,
      domain: ".google.com",
      path: "/",
      secure: true,
    },
    {
      name: "__Secure-1PSIDTS",
      value: merged["__Secure-1PSIDTS"],
      domain: ".google.com",
      path: "/",
      httpOnly: true,
      secure: true,
    },
    // Unrelated cookies that must never be leaked
    {
      name: "NID",
      value: "not-msgprunes-business",
      domain: ".google.com",
      path: "/",
      httpOnly: true,
      secure: true,
    },
    {
      name: "OSID",
      value: "mail-osid",
      domain: "mail.google.com",
      path: "/",
      httpOnly: true,
      secure: true,
    },
    {
      name: "SID",
      value: "youtube-sid",
      domain: ".youtube.com",
      path: "/",
    },
  ];
  if (includeOsid && merged.OSID) {
    list.push({
      name: "OSID",
      value: merged.OSID,
      domain: "messages.google.com",
      path: "/",
      httpOnly: true,
      secure: true,
    });
  }
  return list;
}

export class CdpBrowser {
  constructor(proc, profileDir, chromePath) {
    this.proc = proc;
    this.profileDir = profileDir;
    this.chromePath = chromePath;
    this.waiting = new Map();
    this.nextId = 1;
    this.buffer = "";
    this.sessionHandlers = new Map();
    this.stderrLog = "";
    this.closed = false;

    proc.stderr.on("data", (d) => {
      this.stderrLog += d.toString("utf8");
    });

    proc.stdio[4].on("data", (chunk) => {
      this.buffer += chunk.toString("utf8");
      for (let end; (end = this.buffer.indexOf("\0")) >= 0; ) {
        const raw = this.buffer.slice(0, end);
        this.buffer = this.buffer.slice(end + 1);
        if (!raw) continue;
        const msg = JSON.parse(raw);
        if (msg.id !== undefined) {
          const w = this.waiting.get(msg.id);
          if (!w) continue;
          this.waiting.delete(msg.id);
          if (msg.error) {
            w.reject(new Error(`${w.method}: ${msg.error.message}`));
          } else {
            w.resolve(msg.result);
          }
        } else if (msg.method && msg.sessionId) {
          const handler = this.sessionHandlers.get(msg.sessionId);
          if (handler) handler(msg.method, msg.params || {});
        }
      }
    });
  }

  static launch(opts = {}) {
    const chromePath = opts.chromePath || findChrome();
    if (!chromePath) {
      throw new Error("Chrome/Chromium executable not found; set CHROME=/path/to/chrome");
    }
    const profileDir = makeTempDir("msgprune-chrome-");
    const args = [
      "--headless=new",
      "--remote-debugging-pipe",
      "--enable-unsafe-extension-debugging",
      `--user-data-dir=${profileDir}`,
      "--no-first-run",
      "--no-default-browser-check",
      "--disable-gpu",
      "--window-size=1000,900",
    ];
    if (process.platform === "linux") {
      args.push("--no-sandbox");
    }
    args.push("about:blank");
    const proc = spawn(chromePath, args, {
      stdio: ["ignore", "ignore", "pipe", "pipe", "pipe"],
    });
    registerChildCleanup(proc, profileDir);
    return new CdpBrowser(proc, profileDir, chromePath);
  }

  send(method, params = {}, sessionId = undefined) {
    if (this.closed) {
      return Promise.reject(new Error(`CDP browser already closed (${method})`));
    }
    return new Promise((resolvePromise, rejectPromise) => {
      const id = this.nextId++;
      this.waiting.set(id, { resolve: resolvePromise, reject: rejectPromise, method });
      const payload = { id, method, params };
      if (sessionId) payload.sessionId = sessionId;
      this.proc.stdio[3].write(JSON.stringify(payload) + "\0");
    });
  }

  async loadUnpacked(path) {
    return this.send("Extensions.loadUnpacked", { path });
  }

  async setCookies(cookies) {
    return this.send("Storage.setCookies", { cookies });
  }

  async clearCookies() {
    return this.send("Storage.clearBrowserCookies");
  }

  async findTarget(prefix) {
    const { targetInfos } = await this.send("Target.getTargets");
    return targetInfos.find((t) => t.url.startsWith(prefix));
  }

  async waitForTarget(prefix, timeoutMs = 15000) {
    return until(
      `Chrome target ${prefix}`,
      () => this.findTarget(prefix),
      timeoutMs
    );
  }

  async attachTab(targetId, opts = {}) {
    const { sessionId } = await this.send("Target.attachToTarget", {
      targetId,
      flatten: true,
    });
    const errors = [];
    const consoleErrors = [];
    const dialogs = [];
    let dialogHook = opts.onDialog || null;

    this.sessionHandlers.set(sessionId, (method, params) => {
      if (method === "Runtime.exceptionThrown") {
        const details = params.exceptionDetails || {};
        errors.push(details.exception?.description || details.text || "uncaught exception");
      } else if (method === "Runtime.consoleAPICalled" && params.type === "error") {
        const text = (params.args || []).map((a) => a.value ?? a.description ?? "").join(" ");
        consoleErrors.push(text);
      } else if (method === "Page.javascriptDialogOpening") {
        dialogs.push({ type: params.type, message: params.message });
        let accept = true;
        let promptText;
        if (dialogHook) {
          const decision = dialogHook(params);
          if (decision && typeof decision === "object") {
            accept = decision.accept !== false;
            promptText = decision.promptText;
          } else if (decision === false) {
            accept = false;
          }
        }
        this.send(
          "Page.handleJavaScriptDialog",
          promptText !== undefined ? { accept, promptText } : { accept },
          sessionId
        ).catch(() => {});
      }
    });

    await this.send("Page.enable", {}, sessionId);
    await this.send("Runtime.enable", {}, sessionId);

    const run = async (expression) => {
      const r = await this.send(
        "Runtime.evaluate",
        { expression, awaitPromise: true, returnByValue: true },
        sessionId
      );
      if (r.exceptionDetails) {
        throw new Error(
          `Page JS error: ${r.exceptionDetails.exception?.description || r.exceptionDetails.text}`
        );
      }
      return r.result?.value;
    };

    const text = (id) =>
      run(
        `(() => { const e = document.getElementById(${JSON.stringify(
          id
        )}); return !e || e.hidden || e.closest("[hidden]") ? null : e.textContent.replace(/\\s+/g, " ").trim(); })()`
      );

    const isVisible = (id) =>
      run(
        `(() => { const e = document.getElementById(${JSON.stringify(
          id
        )}); if (!e || e.hidden || e.closest("[hidden]")) return false; const r = e.getBoundingClientRect(); return r.width > 0 && r.height > 0; })()`
      );

    const click = (id) =>
      run(
        `(() => { const e = document.getElementById(${JSON.stringify(
          id
        )}); if (!e) throw new Error("missing #" + ${JSON.stringify(
          id
        )}); e.click(); return true; })()`
      );

    const setInput = (id, value) =>
      run(
        `(() => { const e = document.getElementById(${JSON.stringify(
          id
        )}); if (!e) throw new Error("missing #" + ${JSON.stringify(
          id
        )}); e.value = ${JSON.stringify(
          value
        )}; e.dispatchEvent(new Event("input", { bubbles: true })); e.dispatchEvent(new Event("change", { bubbles: true })); return e.value; })()`
      );

    return {
      targetId,
      sessionId,
      errors,
      consoleErrors,
      dialogs,
      onDialog(fn) {
        dialogHook = fn;
      },
      run,
      text,
      isVisible,
      click,
      setInput,
      front: () => this.send("Target.activateTarget", { targetId }),
      closeTarget: () => this.send("Target.closeTarget", { targetId }),
      navigate: (url) => this.send("Page.navigate", { url }, sessionId),
      assertNoUncaughtErrors: () => {
        assert.deepEqual(
          errors,
          [],
          `Unexpected uncaught JS exceptions: ${errors.join("; ")}`
        );
      },
    };
  }

  async openTab(url, opts = {}) {
    const { targetId } = await this.send("Target.createTarget", { url: "about:blank" });
    const tab = await this.attachTab(targetId, opts);
    await tab.navigate(url);
    const readyExpr =
      url === "about:blank"
        ? `document.readyState === "complete"`
        : `location.href !== "about:blank" && document.readyState === "complete"`;
    await until(
      `document ready for ${url}`,
      () => tab.run(readyExpr),
      opts.timeoutMs ?? 15000,
      40
    );
    return tab;
  }

  async close() {
    if (this.closed) return;
    this.closed = true;
    try {
      this.proc.stdio[3].end();
    } catch {
      // ignore
    }
    if (this.proc.exitCode === null) {
      this.proc.kill("SIGTERM");
      await new Promise((resolveWait) => {
        const t = setTimeout(() => {
          if (this.proc.exitCode === null) this.proc.kill("SIGKILL");
          resolveWait();
        }, 1500);
        this.proc.once("exit", () => {
          clearTimeout(t);
          resolveWait();
        });
      });
    }
    removeDir(this.profileDir);
  }
}

const capsCache = new Map();

export async function detectCapabilities(bin) {
  if (process.env.E2E_CAPS_JSON) {
    try {
      return JSON.parse(process.env.E2E_CAPS_JSON);
    } catch {
      // fall through to probing
    }
  }
  if (capsCache.has(bin)) return capsCache.get(bin);

  const probeDir = makeTempDir("msgprune-caps-");
  try {
    const [rootHelp, appHelp, pairHelp, scanHelp, pruneHelp] = await Promise.all([
      runCli(bin, ["--help"], { isolatedHome: probeDir }),
      runCli(bin, ["app", "-h"], { isolatedHome: probeDir }),
      runCli(bin, ["pair", "-h"], { isolatedHome: probeDir }),
      runCli(bin, ["scan", "-h"], { isolatedHome: probeDir }),
      runCli(bin, ["prune", "-h"], { isolatedHome: probeDir }),
    ]);
    const allHelp = `${rootHelp.stdout}\n${rootHelp.stderr}\n${appHelp.stdout}\n${appHelp.stderr}\n${pairHelp.stdout}\n${pairHelp.stderr}\n${scanHelp.stdout}\n${scanHelp.stderr}\n${pruneHelp.stdout}\n${pruneHelp.stderr}`;

    // Probe corrupt inventory.json guard (5ms)
    const corruptDir = join(probeDir, "corrupt-probe");
    mkdirSync(join(corruptDir, "demo"), { recursive: true });
    writeFileSync(join(corruptDir, "demo", "inventory.json"), "{corrupt-json", "utf8");
    const corruptRes = await runCli(
      bin,
      ["--demo", "--data-dir", corruptDir, "prune"],
      { isolatedHome: probeDir }
    );
    const corruptCombined = `${corruptRes.stdout}\n${corruptRes.stderr}`;
    const corruptFiles = readdirSync(join(corruptDir, "demo"));
    const corruptInvGuard =
      corruptRes.code !== 0 &&
      !/no scan yet/i.test(corruptCombined) &&
      /corrupt inventory/i.test(corruptCombined) &&
      corruptFiles.some((f) => f.startsWith("inventory.json.corrupt-") && f !== "inventory.json");

    // Probe Web UI served assets (30ms)
    let webLocalhostRedirect = false;
    let webFullConvList = false;
    let webLimitSaveTo = false;
    let webUnpair = false;
    let webAlreadyGone = false;
    let webConnectAgainError = false;
    let srv = null;
    try {
      srv = await startAppServer(bin, ["--demo", "--data-dir", join(probeDir, "web")], {
        isolatedHome: probeDir,
      });
      const [htmlRes, jsRes] = await Promise.all([
        apiFetch(srv.baseUrl, srv.key, "/"),
        apiFetch(srv.baseUrl, srv.key, "/app.js"),
      ]);
      const html = htmlRes.text;
      const js = jsRes.text;
      const okAssets =
        htmlRes.status === 200 &&
        jsRes.status === 200 &&
        html.length > 0 &&
        js.length > 0;

      let httpLocalhostRedirect = false;
      try {
        const lhRes = await fetch(`http://localhost:${srv.port}/`, { redirect: "manual" });
        const loc = lhRes.headers.get("location") || "";
        httpLocalhostRedirect =
          lhRes.status >= 300 &&
          lhRes.status < 400 &&
          loc.startsWith(`http://127.0.0.1:${srv.port}`);
      } catch {
        // Ignore if localhost resolves to ::1 when server binds 127.0.0.1
      }

      if (okAssets) {
        webLocalhostRedirect =
          httpLocalhostRedirect ||
          (/location\.hostname\s*===\s*["']localhost["']/.test(js) &&
            /127\.0\.0\.1/.test(js) &&
            /location\.(replace|assign|hostname|host|href)/.test(js));

        const unpairRes = await apiFetch(srv.baseUrl, srv.key, "unpair", { body: {} });
        webUnpair =
          unpairRes.status !== 404 &&
          unpairRes.status !== 405 &&
          /id=["']unpair["']/.test(html) &&
          /id=["']unpair-go["']/.test(html) &&
          (/\/api\/unpair/.test(js) || /api\(["']unpair["']/.test(js));

        webLimitSaveTo =
          /<input[^>]+id=["'](clean-limit|limit)["']/.test(html) &&
          /<input[^>]+id=["']save-to["']/.test(html) &&
          /\bsaveTo\b/.test(js) &&
          /\blimit\b/.test(js);

        webAlreadyGone = /\balreadyGone\b/.test(js) && /delete-result/.test(js);

        webFullConvList =
          /<input[^>]+id=["'](skip-search|conv-search)["']/.test(html) &&
          /(skip-search|conv-search)/.test(js);

        webConnectAgainError =
          /connect-error/.test(js) &&
          /connectAgain/.test(js) &&
          /\.error\b/.test(js) &&
          !/if\s*\(\s*!failed\s*&&\s*!helper\.asking\s*&&\s*last\s*&&\s*last\.error\s*&&\s*!connected\s*\)/.test(
            js
          );
      }
    } finally {
      if (srv) await srv.stop();
    }

    // Probe M1 --save-to index.csv behaviorally (no help-text shortcut)
    let goIndexCsv = false;
    {
      const idxData = join(probeDir, "idx-data");
      const idxSave = join(probeDir, "idx-save");
      const s = await runCli(bin, ["--demo", "--data-dir", idxData, "scan"], {
        isolatedHome: probeDir,
      });
      if (s.code === 0) {
        await runCli(
          bin,
          [
            "--demo",
            "--data-dir",
            idxData,
            "prune",
            "--types",
            "video",
            "--older-than",
            "1y",
            "--apply",
            "--yes",
            "--limit",
            "1",
            "--save-to",
            idxSave,
          ],
          { isolatedHome: probeDir }
        );
        goIndexCsv = existsSync(join(idxSave, "index.csv"));
      }
    }

    const pruneHelpText = `${pruneHelp.stdout}\n${pruneHelp.stderr}`;
    const fakeBackend = /--fake-backend/i.test(allHelp);

    // Probe corrupt session.json unpair handling
    const corruptSessDir = join(probeDir, "corrupt-sess");
    mkdirSync(corruptSessDir, { recursive: true });
    writeFileSync(join(corruptSessDir, "session.json"), "{corrupt-session", "utf8");
    const unpairCorrupt = await runCli(bin, ["--data-dir", corruptSessDir, "unpair"], {
      isolatedHome: probeDir,
    });
    const corruptSessionUnpair =
      unpairCorrupt.code === 0 && /Not paired; nothing to do/.test(unpairCorrupt.stdout);

    // Behavioral probe for MSGPRUNE_FAKE_CONFIG fault/fixture injection
    let fakeFaultInjection = false;
    if (fakeBackend) {
      const fbProbeDir = join(probeDir, "fb-fault-probe");
      const cfgPath = join(probeDir, "fake-probe.json");
      writeFileSync(cfgPath, JSON.stringify({ emoji: "🧪" }), "utf8");
      const fbPair = await runCli(
        bin,
        ["--fake-backend", "--data-dir", fbProbeDir, "pair", "--paste"],
        {
          isolatedHome: probeDir,
          env: { MSGPRUNE_FAKE_CONFIG: cfgPath },
          input: `${makeCurlPaste()}\n`,
        }
      );
      fakeFaultInjection = fbPair.code === 0 && fbPair.stdout.includes("🧪");
    }

    const caps = {
      fakeBackend,
      fakeFaultInjection,
      richFilters:
        /--?skip-pinned/.test(pruneHelpText) &&
        /--?skip-groups/.test(pruneHelpText) &&
        /--?only-groups/.test(pruneHelpText) &&
        /--?direction/.test(pruneHelpText) &&
        /--?protocol/.test(pruneHelpText),
      corruptInvGuard,
      corruptSessionUnpair,
      goIndexCsv,
      webLocalhostRedirect,
      webFullConvList,
      webLimitSaveTo,
      webUnpair,
      webAlreadyGone,
      webConnectAgainError,
    };
    capsCache.set(bin, caps);
    return caps;
  } finally {
    removeDir(probeDir);
  }
}

export function requireCap(t, caps, capName, milestone) {
  if (caps[capName]) return true;
  if (E2E_STRICT) {
    assert.fail(
      `[STRICT] Required capability "${capName}" (${milestone}) is missing in compiled binary/UI`
    );
  }
  t.skip(`[PENDING ${milestone}] ${capName} not yet implemented`);
  return false;
}

export function readJsonl(filePath) {
  const lines = readFileSync(filePath, "utf8")
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter(Boolean);
  return lines.map((l) => JSON.parse(l));
}

export function latestJournalRun(journalsDir) {
  const jFiles = readdirSync(journalsDir)
    .filter((f) => f.endsWith("-prune.jsonl"))
    .sort();
  if (jFiles.length === 0) return [];
  const entries = readJsonl(join(journalsDir, jFiles[jFiles.length - 1]));
  let lastStart = -1;
  for (let i = entries.length - 1; i >= 0; i--) {
    if (entries[i].event === "run_start") {
      lastStart = i;
      break;
    }
  }
  return lastStart >= 0 ? entries.slice(lastStart) : entries;
}

export function sha256File(filePath) {
  return createHash("sha256").update(readFileSync(filePath)).digest("hex");
}

export function parseCsv(text) {
  const rows = [];
  let row = [];
  let field = "";
  let inQuotes = false;
  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (inQuotes) {
      if (ch === '"') {
        if (text[i + 1] === '"') {
          field += '"';
          i++;
        } else {
          inQuotes = false;
        }
      } else {
        field += ch;
      }
    } else if (ch === '"') {
      inQuotes = true;
    } else if (ch === ",") {
      row.push(field);
      field = "";
    } else if (ch === "\n" || ch === "\r") {
      if (ch === "\r" && text[i + 1] === "\n") i++;
      row.push(field);
      field = "";
      if (row.length > 1 || row[0] !== "") rows.push(row);
      row = [];
    } else {
      field += ch;
    }
  }
  if (field !== "" || row.length > 0) {
    row.push(field);
    rows.push(row);
  }
  if (rows.length === 0) return [];
  const header = rows[0];
  return rows.slice(1).map((r) => {
    const obj = {};
    for (let i = 0; i < header.length; i++) obj[header[i]] = r[i] ?? "";
    return obj;
  });
}

export function mediaCategory(mime) {
  if (!mime) return "other";
  if (mime.startsWith("image/")) return "image";
  if (mime.startsWith("video/")) return "video";
  if (mime.startsWith("audio/")) return "audio";
  return "other";
}

export function selectCandidatesFromInventory(inv, opts = {}) {
  const types = opts.types ? new Set(opts.types) : null;
  const skipNames = new Set((opts.skipNames || []).map((s) => s.toLowerCase()));
  const beforeMs = opts.olderThanDate ? new Date(opts.olderThanDate).getTime() : null;
  const out = [];
  for (const conv of Object.values(inv.conversations || {})) {
    if (opts.skipPinned && conv.pinned) continue;
    if (skipNames.has((conv.name || "").toLowerCase())) continue;
    for (const m of conv.items || []) {
      if (m.has_text || !m.on_phone || !Array.isArray(m.media) || m.media.length === 0) {
        continue;
      }
      const cat = mediaCategory(m.media[0].mime);
      if (types && !types.has(cat)) continue;
      const timeMs = Date.parse(m.time);
      if (beforeMs !== null && !(timeMs < beforeMs)) continue;
      out.push({ id: m.id, convId: conv.id, convName: conv.name, time: m.time, timeMs, cat });
    }
  }
  out.sort((a, b) => {
    if (a.timeMs !== b.timeMs) return a.timeMs - b.timeMs;
    return a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
  });
  return opts.limit ? out.slice(0, opts.limit) : out;
}
