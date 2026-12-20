#!/usr/bin/env python3
#
# e2e.py - taskmasterd を子プロセスとして起動し、status の出力とイベントログで状態を確かめる
#
# シナリオ:
#   all       configs/taskmasterd.yaml の 12 program が全部起動する。noisy のディスク消費量を見積もる
#   unchanged 変えていない program の pid が reload で変わらない（シェルの reload と SIGHUP）
#   addremove program を 1 つ消し、1 つ足す
#   resize    numprocs だけを増やし、減らす
#   cmd       cmd を変えると、止めてから起動し直す
#   broken    壊れた設定を読ませても、今の設定のまま動き続ける
#
# all 以外は一時ディレクトリに設定を書き、書き換えて reload する。
#
# 使い方（リポジトリのルートで）:
#   make e2e
#   python3 test/e2e.py resize cmd          # シナリオを選ぶ
#   python3 test/e2e.py --noisy-seconds 600 all   # noisy を 10 分動かして見積もる
#
# 1 つでも FAIL があれば終了コード 1。全シナリオで約 1 分かかる。

import argparse
import codecs
import fcntl
import os
import re
import select
import signal
import struct
import subprocess
import sys
import tempfile
import termios
import time
import traceback

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
BIN = os.path.join(ROOT, "_output/bin/taskmasterd")
CONFIG = os.path.join(ROOT, "configs/taskmasterd.yaml")
TEST_SH = os.path.join(ROOT, "scripts/test.sh")
PROMPT = "taskmaster> "
ESCAPES = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]|\x1b[=>]|[\r\x08]")

results = []


def check(name, ok, detail=""):
    results.append(ok)
    print(("PASS " if ok else "FAIL ") + name + (f"  ({detail})" if detail else ""), flush=True)


def alive(pid):
    try:
        os.kill(int(pid), 0)
        return True
    except (ProcessLookupError, ValueError):
        return False


class Session:
    def __init__(self, config, log):
        self.log = log
        self.master, self.slave = os.openpty()
        # 幅 0 の端末だと readline が 1 文字ごとに折り返して描き直すので、幅を持たせる
        fcntl.ioctl(self.slave, termios.TIOCSWINSZ, struct.pack("HHHH", 40, 120, 0, 0))
        self.proc = subprocess.Popen(
            [BIN, "-c", config, "-l", log],
            stdin=self.slave, stdout=self.slave, stderr=self.slave,
            preexec_fn=self._controlling_tty, env=dict(os.environ, TM_ROOT=ROOT), cwd=os.path.dirname(log),
        )
        _, prompted = self.read_until_quiet(5)
        if not prompted:
            raise RuntimeError("プロンプトが出ない")

    @staticmethod
    def _controlling_tty():
        os.setsid()
        fcntl.ioctl(0, termios.TIOCSCTTY, 0)

    def read_until_quiet(self, timeout, quiet=0.3):
        chunks, tail, end = [], "", time.time() + timeout
        decoder = codecs.getincrementaldecoder("utf-8")(errors="replace")
        last = time.time()
        while time.time() < end:
            ready, _, _ = select.select([self.master], [], [], 0.05)
            if ready:
                try:
                    data = decoder.decode(os.read(self.master, 1 << 16))
                except OSError:
                    break
                chunks.append(data)
                tail = (tail + data)[-4096:]
                last = time.time()
            elif PROMPT in ESCAPES.sub("", tail) and time.time() - last >= quiet:
                return ESCAPES.sub("", "".join(chunks)), True
        return ESCAPES.sub("", "".join(chunks)), False

    def cmd(self, line, timeout=10):
        os.write(self.master, line.encode() + b"\r")
        out, _ = self.read_until_quiet(timeout)
        return [l.rstrip() for l in out.split("\n")[1:] if l.strip() and not l.startswith(PROMPT)]

    def status(self):
        table = {}
        for l in self.cmd("status"):
            f = l.split()
            if len(f) >= 3 and re.fullmatch(r"\S+:\d+", f[0]):
                table[f[0]] = (f[1], f[2])
        return table

    def wait_status(self, pred, timeout=10):
        """pred(status) が真になるまで status を打ち続け、最後の status と、真になったかを返す。"""
        end = time.time() + timeout
        while True:
            st = self.status()
            if pred(st):
                return st, True
            if time.time() >= end:
                return st, False
            time.sleep(0.3)

    def log_lines(self):
        with open(self.log) as f:
            return f.read().splitlines()

    def spawned(self):
        """msg=spawn の行から、id ごとの pid の一覧を返す。"""
        out = {}
        for l in self.log_lines():
            m = re.search(r"msg=spawn id=(\S+) .*pid=(\d+)", l)
            if m:
                out.setdefault(m.group(1), []).append(m.group(2))
        return out

    def quit(self, timeout=30):
        pids = [p for ps in self.spawned().values() for p in ps]
        os.write(self.master, b"quit\r")
        t0 = time.time()
        while self.proc.poll() is None and time.time() - t0 < timeout:
            if select.select([self.master], [], [], 0.1)[0]:
                try:
                    os.read(self.master, 1 << 16)
                except OSError:
                    pass
        code = self.proc.poll()
        check("quit で taskmasterd が終わる", code == 0, f"終了コード {code}、{time.time() - t0:.1f} 秒")
        left = [p for p in pids if alive(p)]
        check(f"quit のあと、起動した子 {len(pids)} 本が残らない", not left, " ".join(left[:5]))

    def close(self):
        if self.proc.poll() is None:
            self.proc.send_signal(signal.SIGTERM)
            self.proc.wait(timeout=30)
        for fd in (self.master, self.slave):
            try:
                os.close(fd)
            except OSError:
                pass


def all_running(ids):
    return lambda st: all(st.get(i, ("", ""))[0] == "RUNNING" for i in ids)


def pids_of(st, ids):
    return {i: st.get(i, ("-", "-"))[1] for i in ids}


# --- configs/taskmasterd.yaml ------------------------------------------------

# autostart: true の program と numprocs。manual だけが autostart: false
AUTOSTART = {"healthy": 2, "workers": 4, "oneshot": 1, "crashloop": 1, "reaper": 1, "earlyexit": 1,
             "slowstop": 1, "stubborn": 1, "noisy": 1, "silent": 1, "fullbuf": 8}
LONG_RUNNING = ["healthy:0", "healthy:1", "workers:0", "workers:1", "workers:2", "workers:3",
                "slowstop:0", "stubborn:0", "noisy:0", "silent:0"]
NOISY_FILES = ["/tmp/tm-noisy.stdout", "/tmp/tm-noisy.stderr"]


def size(paths):
    return sum(os.path.getsize(p) for p in paths if os.path.exists(p))


def scenario_all(workdir, noisy_seconds):
    s = Session(CONFIG, os.path.join(workdir, "all.log"))
    try:
        st, ok = s.wait_status(all_running(LONG_RUNNING), timeout=15)
        check("生き続ける program の 10 本が RUNNING になる", ok,
              " ".join(f"{i}={st.get(i, ('?',))[0]}" for i in LONG_RUNNING if st.get(i, ("",))[0] != "RUNNING"))
        spawned = s.spawned()
        missing = [f"{n}:{i}" for n, k in AUTOSTART.items() for i in range(k) if f"{n}:{i}" not in spawned]
        total = sum(AUTOSTART.values())
        check(f"autostart の 11 program・{total} 本が全部起動する", not missing, " ".join(missing))
        check("manual:0 は起動せず STOPPED のまま", "manual:0" not in spawned and st.get("manual:0", ("",))[0] == "STOPPED",
              str(st.get("manual:0")))
        check(f"status に 12 program・{total + 1} 本が出る", len(st) == total + 1, f"{len(st)} 本")

        size0, t0 = size(NOISY_FILES), time.time()
        time.sleep(noisy_seconds)
        grown, dt = size(NOISY_FILES) - size0, time.time() - t0
        rate = grown / dt
        check("noisy の出力ファイルが伸びる", grown > 0, f"{dt:.0f} 秒で {grown} バイト")
        print(f"     noisy の出力（stdout + stderr）: {rate / 1024:.1f} KiB/秒。この速さが続くと"
              f" 1 時間で {rate * 3600 / 2**20:.0f} MiB、1 日で {rate * 86400 / 2**30:.1f} GiB"
              f"（{dt:.0f} 秒の計測からの試算）", flush=True)
        s.quit()
    finally:
        s.close()


# --- reload ------------------------------------------------------------------

def program_yaml(name, numprocs=1, args=(), extra=""):
    cmd = ", ".join(f'"{a}"' for a in (TEST_SH, *args))
    return (f"  {name}:\n    cmd: [{cmd}]\n    numprocs: {numprocs}\n    stoptime: 3\n"
            f"    env:\n      TM_NAME: {name}\n      TM_INTERVAL: \"1\"\n{extra}")


BASE = {"alpha": {}, "beta": {"numprocs": 2}, "gamma": {}}


def write_config(path, programs):
    with open(path, "w") as f:
        f.write("programs:\n" + "".join(program_yaml(n, **kw) for n, kw in programs.items()))


def ids(programs):
    return [f"{n}:{i}" for n, kw in programs.items() for i in range(kw.get("numprocs", 1))]


class ReloadCase:
    """BASE の設定で起動し、全プロセスが RUNNING になるまで待つ。"""

    def __init__(self, workdir, name):
        self.config = os.path.join(workdir, name + ".yaml")
        write_config(self.config, BASE)
        self.s = Session(self.config, os.path.join(workdir, name + ".log"))
        self.st, ok = self.s.wait_status(all_running(ids(BASE)))
        if not ok:
            raise RuntimeError(f"BASE の設定で RUNNING にならない: {self.st}")

    def reload(self, programs=None, text=None):
        if text is not None:
            with open(self.config, "w") as f:
                f.write(text)
        elif programs is not None:
            write_config(self.config, programs)
        return self.s.cmd("reload")

    def check_pids_kept(self, st, keep, label):
        before, after = pids_of(self.st, keep), pids_of(st, keep)
        changed = {i: f"{before[i]}->{after[i]}" for i in keep if before[i] != after[i]}
        check(f"{label}: {' '.join(keep)} の pid が変わらない", not changed, str(changed))


def scenario_unchanged(workdir, _):
    c = ReloadCase(workdir, "unchanged")
    s = c.s
    try:
        every = ids(BASE)
        reply = c.reload()
        check("ファイルを変えずに reload すると no changes", reply == ["no changes"], str(reply))
        time.sleep(1.5)
        c.check_pids_kept(s.status(), every, "reload のあと")

        os.kill(s.proc.pid, signal.SIGHUP)
        time.sleep(1.5)
        line = [l for l in s.log_lines() if "msg=reload by=signal" in l]
        check("SIGHUP で msg=reload by=signal unchanged=3 を書く", bool(line) and line[-1].endswith("unchanged=3"),
              line[-1] if line else "行が無い")
        c.check_pids_kept(s.status(), every, "SIGHUP のあと")

        # exitcodes: [0, 0] は既定の [0] と同じ意味なので、書き方が違っても unchanged
        same = {**BASE, "gamma": {"extra": "    exitcodes: [0, 0]\n"}}
        reply = c.reload(same)
        check("意味の同じ書き換え（exitcodes: [0, 0]）は no changes", reply == ["no changes"], str(reply))
        time.sleep(1.5)
        c.check_pids_kept(s.status(), every, "意味の同じ書き換えのあと")
        by_reload = [l for l in s.log_lines() if "by=reload" in l]
        check("3 回の reload で by=reload の遷移が 1 つも無い", not by_reload, by_reload[0] if by_reload else "")
        s.quit()
    finally:
        s.close()


def scenario_addremove(workdir, _):
    c = ReloadCase(workdir, "addremove")
    s = c.s
    try:
        gamma = c.st["gamma:0"][1]
        new = {"alpha": {}, "beta": {"numprocs": 2}, "delta": {}}
        reply = c.reload(new)
        check("gamma を消して delta を足すと、2 つの行と 2 unchanged",
              reply == ["delta: added", "gamma: removed", "2 unchanged"], str(reply))
        st, ok = s.wait_status(lambda st: all_running(["delta:0"])(st) and "gamma:0" not in st)
        check("delta:0 が RUNNING になり、gamma:0 が status から消える", ok, str({k: st.get(k) for k in ("delta:0", "gamma:0")}))
        check("消した gamma:0 の子が終わっている", not alive(gamma), f"pid {gamma}")
        lines = s.log_lines()
        check("gamma:0 の停止の行に by=reload が出る",
              any("id=gamma:0 from=RUNNING to=STOPPING" in l and "by=reload" in l for l in lines))
        check("delta:0 の起動の行に by=reload が出る",
              any("id=delta:0 from=STOPPED to=STARTING" in l and "by=reload" in l for l in lines))
        c.check_pids_kept(st, ids({"alpha": {}, "beta": {"numprocs": 2}}), "足す・消すのあと")
        s.quit()
    finally:
        s.close()


def scenario_resize(workdir, _):
    c = ReloadCase(workdir, "resize")
    s = c.s
    try:
        others = ["alpha:0", "gamma:0"]
        reply = c.reload({**BASE, "beta": {"numprocs": 4}})
        check("beta の numprocs を 2 -> 4 にすると resized の行", reply == ["beta: resized (2 -> 4)", "2 unchanged"], str(reply))
        st, ok = s.wait_status(all_running(["beta:2", "beta:3"]))
        check("増やした beta:2 と beta:3 が RUNNING になる", ok, str({k: st.get(k) for k in ("beta:2", "beta:3")}))
        c.check_pids_kept(st, ["beta:0", "beta:1", *others], "2 -> 4 のあと")

        dropped = pids_of(st, ["beta:1", "beta:2", "beta:3"])
        c.st = st
        reply = c.reload({**BASE, "beta": {"numprocs": 1}})
        check("beta の numprocs を 4 -> 1 にすると resized の行", reply == ["beta: resized (4 -> 1)", "2 unchanged"], str(reply))
        st, ok = s.wait_status(lambda st: not any(k in st for k in dropped))
        check("減らした beta:1〜beta:3 が status から消える", ok, " ".join(k for k in dropped if k in st))
        left = [f"{k}={p}" for k, p in dropped.items() if alive(p)]
        check("減らした 3 本の子が終わっている", not left, " ".join(left))
        c.check_pids_kept(st, ["beta:0", *others], "4 -> 1 のあと")
        s.quit()
    finally:
        s.close()


def scenario_cmd(workdir, _):
    c = ReloadCase(workdir, "cmd")
    s = c.s
    try:
        old = c.st["alpha:0"][1]
        reply = c.reload({**BASE, "alpha": {"args": ["v2"]}})
        check("alpha の cmd を変えると changed の行", reply == ["alpha: changed", "2 unchanged"], str(reply))
        st, ok = s.wait_status(lambda st: st.get("alpha:0", ("", old))[1] not in ("-", old) and st["alpha:0"][0] == "RUNNING")
        new = st.get("alpha:0", ("", "-"))[1]
        check("alpha:0 が別の pid で RUNNING になる", ok, f"{old} -> {st.get('alpha:0')}")
        check("古い alpha:0 の子が終わっている", not alive(old), f"pid {old}")
        try:
            with open(f"/proc/{new}/cmdline", "rb") as f:
                argv = f.read().split(b"\0")
        except OSError:
            argv = []
        check("新しい alpha:0 の子は新しい cmd で動く", b"v2" in argv, str(argv))

        lines = s.log_lines()

        def first(pat):
            return next((i for i, l in enumerate(lines) if re.search(pat, l)), -1)

        steps = [first(rf"id=alpha:0 from=RUNNING to=STOPPING .*pid={old} .*by=reload"),
                 first(rf"id=alpha:0 from=STOPPING to=STOPPED .*pid={old}"),
                 first(r"id=alpha:0 from=STOPPED to=STARTING .*by=reload"),
                 first(rf"msg=spawn id=alpha:0 .*pid={new}")]
        check("イベントログで STOPPING -> STOPPED -> STARTING -> spawn の順に並ぶ",
              -1 not in steps and steps == sorted(steps), f"行番号 {steps}")
        c.check_pids_kept(st, ["beta:0", "beta:1", "gamma:0"], "cmd を変えたあと")
        s.quit()
    finally:
        s.close()


def scenario_broken(workdir, _):
    c = ReloadCase(workdir, "broken")
    s = c.s
    every = ids(BASE)
    base_text = open(c.config).read()
    try:
        cases = [
            ("知らないフィールド", base_text.replace("    numprocs: 2\n", "    numprocs: 2\n    cmdd: x\n"), 'unknown field "cmdd"'),
            ("numprocs: 0", base_text.replace("numprocs: 2", "numprocs: 0"), "numprocs must be >= 1"),
            ("YAML の構文エラー", base_text + "  : [\n", ""),
            ("開けない出力先", base_text.replace("    stoptime: 3\n", "    stoptime: 3\n    stdout: /nonexistent/dir/out\n", 1),
             "/nonexistent/dir/out"),
        ]
        for label, text, want in cases:
            errors = len([l for l in s.log_lines() if "level=ERROR msg=reload" in l])
            reply = c.reload(text=text)
            ok = len(reply) == 1 and reply[0].startswith("reload: ERROR (") and want in reply[0]
            check(f"{label}: reload が ERROR を返す", ok, reply[0] if reply else "応答が無い")
            errs = [l for l in s.log_lines() if "level=ERROR msg=reload" in l]
            check(f"{label}: イベントログに level=ERROR msg=reload を 1 行書く", len(errs) == errors + 1)
            time.sleep(1)
            st = s.status()
            check(f"{label}: 全プロセスが RUNNING のまま", all_running(every)(st))
            c.check_pids_kept(st, every, label)

        os.kill(s.proc.pid, signal.SIGHUP)
        time.sleep(1)
        check("壊れた設定で SIGHUP を受けると by=signal の ERROR を書く",
              any("level=ERROR msg=reload by=signal" in l for l in s.log_lines()))
        check("SIGHUP のあとも taskmasterd が動いている", s.proc.poll() is None)
        c.check_pids_kept(s.status(), every, "壊れた設定で SIGHUP のあと")

        reply = c.reload(text=base_text)
        check("元の設定に戻して reload すると no changes（今の設定のままだった）", reply == ["no changes"], str(reply))
        s.quit()
    finally:
        s.close()


SCENARIOS = {
    "all": scenario_all,
    "unchanged": scenario_unchanged,
    "addremove": scenario_addremove,
    "resize": scenario_resize,
    "cmd": scenario_cmd,
    "broken": scenario_broken,
}


def main():
    ap = argparse.ArgumentParser(description="taskmasterd の E2E シナリオを回す")
    ap.add_argument("scenarios", nargs="*", metavar="SCENARIO",
                    help=f"回すシナリオ（{' '.join(SCENARIOS)}）。省略すると全部")
    ap.add_argument("--noisy-seconds", type=float, default=10, help="all で noisy の出力量を測る秒数（既定 10）")
    args = ap.parse_args()
    unknown = [n for n in args.scenarios if n not in SCENARIOS]
    if unknown:
        ap.error(f"知らないシナリオ: {' '.join(unknown)}")
    if not os.path.exists(BIN):
        sys.exit(f"{BIN} が無い。先に make build を実行する")
    workdir = tempfile.mkdtemp(prefix="taskmaster-e2e-")
    print(f"設定とイベントログ: {workdir}", flush=True)
    for name in args.scenarios or SCENARIOS:
        print(f"\n== {name}", flush=True)
        try:
            SCENARIOS[name](workdir, args.noisy_seconds)
        except Exception:
            check(f"{name} が最後まで進む", False, traceback.format_exc().strip().splitlines()[-1])
            traceback.print_exc()
    failed = results.count(False)
    print(f"\n{len(results) - failed}/{len(results)} PASS。設定とイベントログ: {workdir}")
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()
