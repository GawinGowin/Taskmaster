#!/usr/bin/env python3
#
# check-defense.py - ディフェンスで試される操作を、擬似端末越しに taskmasterd に打って確かめる
#
# configs/taskmasterd.yaml で taskmasterd を 3 回起動し、次を見る。
#   1 回目: 子の kill、FATAL からの start、stop / start / restart、変な入力、大量出力、quit
#   2 回目: 上キーで 1 回目に打った quit が出る（履歴ファイル）、Ctrl-D で抜ける
#   3 回目: 外から SIGTERM を送る
# 抜けるたびに、子と孫が残っていないこと、端末の設定（termios）が起動前と同じことを見る。
#
# 使い方（リポジトリのルートで）:
#   make build && python3 scripts/check-defense.py
#
# 1 つでも FAIL があれば終了コード 1。全体で約 1 分半かかる。
# イベントログは一時ディレクトリに書き、最後にそのパスを出す。
# HOME もその一時ディレクトリにするので、履歴ファイル（$HOME/.taskmaster_history）もそこにできる。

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
FULLBUF = "/tmp/tm-fullbuf.stdout"
NOISY = "/tmp/tm-noisy.stdout"
PROMPT = "taskmaster> "
ESCAPES = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]|\x1b[=>]|[\r\x08]")
FULLBUF_LINE = re.compile(r"^[0-9]{7} [0-9]{3} x{87}$")
STABLE = ["workers:0", "workers:1", "workers:2", "workers:3", "noisy:0", "silent:0", "stubborn:0", "slowstop:0"]

results = []


def check(name, ok, detail=""):
    results.append(ok)
    print(("PASS " if ok else "FAIL ") + name + (f"  ({detail})" if detail else ""), flush=True)


class Session:
    def __init__(self, logdir, name):
        self.log = os.path.join(logdir, name + ".log")
        self.master, self.slave = os.openpty()
        # 幅 0 の端末だと readline が 1 文字ごとに折り返して描き直すので、実際の端末と同じく幅を持たせる
        fcntl.ioctl(self.slave, termios.TIOCSWINSZ, struct.pack("HHHH", 40, 120, 0, 0))
        self.termios_before = termios.tcgetattr(self.slave)
        self.proc = subprocess.Popen(
            [BIN, "-c", CONFIG, "-l", self.log],
            stdin=self.slave, stdout=self.slave, stderr=self.slave,
            preexec_fn=self._controlling_tty, env=dict(os.environ, TM_ROOT=ROOT, HOME=logdir), cwd=logdir,
        )
        self.read_until_quiet(5)

    @staticmethod
    def _controlling_tty():
        os.setsid()
        fcntl.ioctl(0, termios.TIOCSCTTY, 0)

    def read_until_quiet(self, timeout, quiet=0.3):
        """プロンプトが出て quiet 秒なにも来なくなるまで読み、読んだ文字列と、プロンプトが出たかを返す。"""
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
        t0 = time.time()
        out, prompted = self.read_until_quiet(timeout)
        lines = [l for l in out.split("\n")[1:] if l.strip() and not l.startswith(PROMPT)]
        return lines, prompted, time.time() - t0

    def status(self):
        lines, _, dt = self.cmd("status")
        table = {}
        for l in lines:
            f = l.split()
            if len(f) >= 3 and re.fullmatch(r"\S+:\d+", f[0]):
                table[f[0]] = (f[1], f[2])
        return table, dt

    def kill_running(self, id_, sig):
        """id_ の子に sig を送り、送った pid を返す。reaper のように自分で終わる子は、起動し直すのを待って送り直す。"""
        end = time.time() + 10
        while time.time() < end:
            state, pid = self.status()[0][id_]
            if state == "RUNNING":
                try:
                    os.kill(int(pid), sig)
                    return pid
                except ProcessLookupError:
                    pass
            time.sleep(0.5)
        return "-"

    def log_lines(self):
        with open(self.log) as f:
            return f.read().splitlines()

    def spawned(self):
        return {int(m.group(1)) for l in self.log_lines() for m in [re.search(r"msg=spawn .* pid=(\d+)", l)] if m}

    def finish(self, how):
        pids = self.spawned()
        if how == "quit":
            os.write(self.master, b"quit\r")
        elif how == "Ctrl-D":
            os.write(self.master, b"\x04")
        else:
            self.proc.send_signal(signal.SIGTERM)
        t0 = time.time()
        while self.proc.poll() is None and time.time() - t0 < 30:
            if select.select([self.master], [], [], 0.1)[0]:
                self._drain()
        code = self.proc.poll()
        check(f"{how} で taskmasterd が終わる", code == 0, f"終了コード {code}、{time.time() - t0:.1f} 秒")
        time.sleep(0.5)
        ps = subprocess.run(["ps", "-eo", "pid=,pgid=,args="], capture_output=True, text=True).stdout
        left = [l.strip() for l in ps.splitlines() if int(l.split()[1]) in pids or int(l.split()[0]) in pids]
        check(f"{how} のあと、子も孫も残らない（起動した子 {len(pids)} 本）", not left, "; ".join(left[:3]))
        now = termios.tcgetattr(self.slave)
        flags = {n: bool(now[3] & getattr(termios, n)) for n in ("ISIG", "ICANON", "ECHO")}
        check(f"{how} のあと、端末の設定が起動前と同じ", now == self.termios_before and all(flags.values()), str(flags))
        os.close(self.master)
        os.close(self.slave)

    def _drain(self):
        try:
            os.read(self.master, 1 << 16)
        except OSError:
            pass

    def kill_if_running(self):
        if self.proc.poll() is None:
            self.proc.send_signal(signal.SIGTERM)
            self.proc.wait(timeout=30)


def main_session(logdir):
    fullbuf_offset = os.path.getsize(FULLBUF) if os.path.exists(FULLBUF) else 0
    s = Session(logdir, "main")
    try:
        time.sleep(5)  # starttime: 3 を過ぎて RUNNING になるのを待つ
        st0, _ = s.status()
        noisy0 = os.path.getsize(NOISY) if os.path.exists(NOISY) else 0

        # 子を kill すると autorestart に従う
        killed = {}
        for pid_of, sig in (("oneshot:0", signal.SIGKILL), ("healthy:0", signal.SIGKILL), ("healthy:1", signal.SIGTERM), ("reaper:0", signal.SIGKILL)):
            killed[pid_of] = s.kill_running(pid_of, sig)
        time.sleep(4.5)
        st, _ = s.status()
        for pid_of, label in (("healthy:0", "SIGKILL、unexpected"), ("healthy:1", "SIGTERM で 143、unexpected"), ("reaper:0", "SIGKILL、always")):
            check(f"{pid_of} を kill すると起動し直す（{label}）", st[pid_of][1] not in ("-", killed[pid_of]), f"{killed[pid_of]} -> {st[pid_of]}")
        # oneshot は kill しなくても約 8 秒で 0 終了して EXITED になるので、SIGKILL で終わった行まで見る
        by_kill = [l for l in s.log_lines() if "id=oneshot:0 from=RUNNING to=EXITED" in l and "signal=9" in l]
        check("oneshot:0 を kill しても起動し直さない（autorestart: never）",
              killed["oneshot:0"] != "-" and bool(by_kill) and st["oneshot:0"][0] == "EXITED", f"{killed['oneshot:0']} -> {st['oneshot:0']}")

        # FATAL から start で戻る
        check("earlyexit が FATAL になっている", st["earlyexit:0"][0] == "FATAL", str(st["earlyexit:0"]))
        s.cmd("start earlyexit")
        time.sleep(4)
        st, _ = s.status()
        back = [l for l in s.log_lines() if "id=earlyexit:0 from=FATAL to=STARTING" in l and "by=shell" in l]
        check("start earlyexit で FATAL から STARTING に戻り、また FATAL になる", bool(back) and st["earlyexit:0"][0] == "FATAL", st["earlyexit:0"][0])

        # stop healthy で止まったまま
        s.cmd("stop healthy")
        time.sleep(6)
        st, _ = s.status()
        lines = s.log_lines()
        stops = [i for i, l in enumerate(lines) if re.search(r"id=healthy:\d from=RUNNING to=STOPPING", l)]
        check("stop healthy で 2 本とも STOPPED のまま", all(st[f"healthy:{i}"][0] == "STOPPED" for i in (0, 1)))
        check("stop healthy の停止の行に by=shell が出る", len(stops) >= 2 and all("by=shell" in lines[i] for i in stops[-2:]))
        check("stop healthy のあと起動し直さない", bool(stops) and not [l for l in lines[stops[-1]:] if re.search(r"id=healthy:\d from=STOPPED to=STARTING", l)])

        # start / restart で healthy の pid だけが変わる
        before = {k: st[k][1] for k in STABLE}
        s.cmd("start healthy")
        time.sleep(4.5)
        st, _ = s.status()
        started = (st["healthy:0"][1], st["healthy:1"][1])
        check("start healthy で 2 本とも RUNNING", all(st[f"healthy:{i}"][0] == "RUNNING" for i in (0, 1)), str(started))
        s.cmd("restart healthy", timeout=20)
        time.sleep(4.5)
        st, _ = s.status()
        restarted = (st["healthy:0"][1], st["healthy:1"][1])
        check("restart healthy で 2 本とも pid が変わる", all(a != b and b != "-" for a, b in zip(started, restarted)), f"{started} -> {restarted}")
        check("start / restart healthy でほかの program の pid は変わらない", before == {k: st[k][1] for k in STABLE})

        # 変な入力でも落ちない
        odd = ["start nosuch", "start", "stop", "restart", "status nosuch", "", "   ", "start healthy:99", "start healthy:x",
               "start healthy:", "stop :0", "frobnicate", "日本語", "start healthy healthy:0", "z" * 4096]
        for line in odd:
            reply, prompted, dt = s.cmd(line, timeout=30)
            shown = line if len(line) <= 30 else f"{line[:10]}...（{len(line)} 文字）"
            first = reply[0][:60] if reply else ""
            check(f"入力 {shown!r} で落ちず、プロンプトに戻る", prompted and s.proc.poll() is None, f"{dt:.2f} 秒、{first!r}")

        # 大量出力で何も止まらない
        st, dt = s.status()
        check("noisy の出力ファイルが伸び続ける", os.path.getsize(NOISY) > noisy0, f"{noisy0} -> {os.path.getsize(NOISY)} バイト")
        check("noisy と fullbuf が動いていても status が 1 秒以内に返る", dt < 1.0, f"{dt:.2f} 秒")
        check("最初から最後まで、ほかの program の pid が変わらない", all(st[k][1] == st0[k][1] for k in STABLE))
        exits = [l for l in s.log_lines() if re.search(r"id=fullbuf:\d from=RUNNING to=EXITED", l)]
        check("fullbuf の 8 本が exitcode 0 で終わる", len(exits) == 8 and all("expected=true" in l for l in exits), f"{len(exits)} 本")
        with open(FULLBUF, "rb") as f:
            f.seek(fullbuf_offset)
            new = f.read().decode(errors="replace").splitlines()
        broken = [l for l in new if not FULLBUF_LINE.match(l)]
        check("fullbuf の出力が 4000 行で、壊れた行が無い", len(new) == 4000 and not broken, f"{len(new)} 行、壊れた行 {len(broken)}")

        s.finish("quit")
    finally:
        s.kill_if_running()


def exit_session(logdir, how):
    s = Session(logdir, how)
    try:
        time.sleep(5)
        if how == "Ctrl-D":
            os.write(s.master, b"\x1b[A")
            out, _ = s.read_until_quiet(5)
            check("起動し直しても、上キーで前回の最後のコマンド（quit）が出る", out.rstrip().endswith(PROMPT + "quit"), repr(out[-40:]))
            os.write(s.master, b"\x15")  # Ctrl-U で行を消す。行が空でないと Ctrl-D は EOF にならない
            s.read_until_quiet(5)
        s.finish(how)
    finally:
        s.kill_if_running()


def run_session(name, fn, *args):
    """status の表が崩れたときの KeyError なども FAIL 1 つにして、次のセッションに進む。"""
    try:
        fn(*args)
    except Exception:
        check(f"{name} が最後まで進む", False, traceback.format_exc().strip().splitlines()[-1])
        traceback.print_exc()


def main():
    if not os.path.exists(BIN):
        sys.exit(f"{BIN} が無い。先に make build を実行する")
    logdir = tempfile.mkdtemp(prefix="check-defense-")
    print(f"イベントログ: {logdir}", flush=True)
    run_session("1 回目（kill・start・変な入力・大量出力・quit）", main_session, logdir)
    run_session("2 回目（Ctrl-D）", exit_session, logdir, "Ctrl-D")
    run_session("3 回目（SIGTERM）", exit_session, logdir, "SIGTERM")
    failed = results.count(False)
    print(f"\n{len(results) - failed}/{len(results)} PASS。イベントログ: {logdir}")
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()
