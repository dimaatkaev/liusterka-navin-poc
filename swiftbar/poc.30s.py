#!/usr/bin/python3
# <swiftbar.title>Ollama: токены по моделям</swiftbar.title>
# <swiftbar.desc>Токены Ollama по моделям (через ollamameter), модели в памяти, сборщик PoC</swiftbar.desc>
# <swiftbar.hideRunInTerminal>true</swiftbar.hideRunInTerminal>
# <swiftbar.hideDisableBrew>true</swiftbar.hideDisableBrew>
"""Плагин SwiftBar: раз в 30 с показывает расход токенов Ollama по моделям.

Токены считает прокси ollamameter (cmd/ollamameter) и пишет в data/ollama-usage.db:
сама Ollama статистику не хранит. Учитываются только запросы через прокси (:11433).

Строка меню: модель в памяти и токены за сегодня.
Меню: токены по моделям за сегодня и за все время, по клиентам,
модели в памяти Ollama, состояние сборщика PoC.
"""
import datetime as dt
import json
import os
import sqlite3
import urllib.request

POC = os.path.dirname(os.path.dirname(os.path.realpath(__file__)))
USAGE_DB = os.path.join(POC, "data", "ollama-usage.db")
POC_DB = os.path.join(POC, "data", "poc.db")
COLLECTOR_LOG = os.path.join(POC, "data", "collector.log")
COLLECTOR_PID = os.path.join(POC, "data", "collector.pid")
EXTRACT_PID = os.path.join(POC, "data", "extract.pid")
DAY3_PID = os.path.join(POC, "data", "day3.pid")
METER_LOG = os.path.join(POC, "data", "ollamameter.log")
OLLAMA = "http://localhost:11434"
METER = "http://localhost:11433"
OLLAMA_LOG = "/opt/homebrew/var/log/ollama.log"
MONO = "font=Menlo size=12"


def get_json(base, path):
    try:
        with urllib.request.urlopen(base + path, timeout=2) as r:
            return json.load(r)
    except Exception:
        return None


def pid_alive(path):
    try:
        os.kill(int(open(path).read().strip()), 0)
        return True
    except Exception:
        return False


def ro(path):
    # Только чтение: в базы пишут прокси и сборщик.
    return sqlite3.connect(f"file:{path}?mode=ro", uri=True, timeout=2)


def safe(s):
    # Модель и User-Agent приходят от клиентов прокси: «|» и переводы строк
    # SwiftBar понял бы как параметры пункта меню (bash=…) и новые пункты.
    s = str(s or "?")
    return "".join(c if c.isprintable() else " " for c in s).replace("|", "¦").strip() or "?"


def tok(n):
    n = n or 0
    if n >= 1e6:
        return f"{n / 1e6:.1f}M"
    if n >= 1e3:
        return f"{n / 1e3:.1f}k"
    return str(n)


def open_cmd(path, app=None):
    args = ["param1=-a", f"param2={app}", f"param3={path}"] if app else [f"param1={path}"]
    return "bash=/usr/bin/open " + " ".join(args)


def usage_rows(con, since=None):
    # Скорость — только по запросам /api, где Ollama сообщает время генерации.
    where, args = ("WHERE ts >= ?", (since,)) if since else ("", ())
    return con.execute(f"""
        SELECT model, count(*), sum(prompt_tokens), sum(output_tokens),
               sum(CASE WHEN eval_ms > 0 THEN output_tokens END), sum(eval_ms),
               sum(status >= 400)
        FROM usage {where} GROUP BY model ORDER BY sum(prompt_tokens + output_tokens) DESC""", args).fetchall()


def model_lines(rows):
    out = []
    for model, n, tin, tout, tout_timed, eval_ms, errs in rows:
        speed = f"  {tout_timed / eval_ms * 1000:5.1f} ток/с" if eval_ms else ""
        bad = f"  ошибок {errs}" if errs else ""
        out.append(f"{safe(model)[:40]:<22} {n:>5} выз.  {tok(tin):>7} → {tok(tout):>7}{speed}{bad} | {MONO}")
    return out


def main():
    out = []
    version = get_json(OLLAMA, "/api/version")
    meter_up = get_json(METER, "/api/version") is not None
    ps = (get_json(OLLAMA, "/api/ps") or {}).get("models", [])

    # Сегодня — с локальной полуночи; в базе время UTC.
    midnight = dt.datetime.now().astimezone().replace(hour=0, minute=0, second=0, microsecond=0)
    since = midnight.astimezone(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    today = total = clients = []
    err = None
    try:
        con = ro(USAGE_DB)
        today, total = usage_rows(con, since), usage_rows(con)
        clients = con.execute("""
            SELECT coalesce(nullif(client, ''), '?'), count(*), sum(prompt_tokens + output_tokens)
            FROM usage WHERE ts >= ? GROUP BY 1 ORDER BY 3 DESC LIMIT 8""", (since,)).fetchall()
        con.close()
    except sqlite3.Error as e:
        err = str(e)

    today_tok = sum((r[2] or 0) + (r[3] or 0) for r in today)

    # Строка меню
    if version is None:
        title, color = "🦙 off", "red"
    elif ps:
        title, color = f"🦙 {safe(ps[0]['name'])}", None
    else:
        title, color = "🦙", None
    title += f" · {tok(today_tok)} ток."
    if version is not None and not meter_up:
        title, color = title + " ⚠︎", "orange"
    out.append(title + (f" | color={color}" if color else ""))
    out.append("---")

    # Токены по моделям
    out.append("Сегодня: вызовы, вход → выход, скорость | size=12")
    out.extend(model_lines(today) or ["нет запросов"])
    out.append("---")
    out.append("За все время")
    out.extend("--" + l for l in (model_lines(total) or ["нет запросов"]))
    out.append("По клиентам за сегодня")
    for client, n, t in clients or [("нет запросов", 0, 0)]:
        out.append(f"--{safe(client)[:40]:<40} {n:>5} выз.  {tok(t):>7} ток. | {MONO}")
    if err:
        out.append(f"База статистики: {err} | color=red")
    if not meter_up:
        out.append("ollamameter не запущен: токены не считаются | color=orange")
    out.append("Учитываются только запросы через :11433 | size=11 color=gray")
    out.append("---")

    # Ollama
    out.append(f"Ollama {safe(version.get('version'))}" if version else "Ollama не отвечает | color=red")
    for m in ps:
        share = 100 * m.get("size_vram", 0) // max(m["size"], 1)
        warn = "" if share == 100 else " | color=orange"
        out.append(f"--{safe(m['name'])}: {m['size'] / 1e9:.1f} ГБ, GPU {share}%, до {m.get('expires_at', '')[11:16]}{warn}")
    if version and not ps:
        out.append("--нет загруженных моделей")
    out.append("--Лог Ollama | " + open_cmd(OLLAMA_LOG, "Console"))
    out.append("--Лог ollamameter | " + open_cmd(METER_LOG, "Console"))

    # Сборщик PoC
    alive = pid_alive(COLLECTOR_PID)
    out.append("Сборщик PoC" + ("" if alive else ": остановлен | color=red"))
    try:
        con = ro(POC_DB)
        n, full, be = con.execute(
            "SELECT count(*), sum(text_status = 'full'), sum(lang = 'be') FROM articles").fetchone()
        out.append(f"--Статей {n}, полный текст {full / max(n, 1):.0%}, белорусских {be} | {MONO}")
        # День 2: извлечение фактов идет часами, показываем, сколько готово.
        ext = con.execute("SELECT count(*) FROM extractions").fetchone()[0]
        state = "идет" if pid_alive(EXTRACT_PID) else "остановлено"
        out.append(f"--Извлечение фактов: {ext} статей, {state} | {MONO}")
        # День 3: пересказы, переводы и решения судьи.
        sums, trans, judged, total = con.execute("""
            SELECT (SELECT count(*) FROM summaries WHERE original_id IS NULL),
                   (SELECT count(*) FROM summaries WHERE original_id IS NOT NULL),
                   (SELECT count(judge_verdict) FROM statements), (SELECT count(*) FROM statements)""").fetchone()
        state = "идет" if pid_alive(DAY3_PID) else "остановлен"
        out.append(f"--День 3: пересказов {sums}, переводов {trans}, судья {judged}/{total}, {state} | {MONO}")
        con.close()
    except sqlite3.Error as e:
        out.append(f"--База PoC: {e} | color=red")
    out.append("--Лог сборщика | " + open_cmd(COLLECTOR_LOG, "Console"))
    out.append("---")
    out.append("Открыть папку PoC | " + open_cmd(POC))
    out.append("Обновить | refresh=true")
    print("\n".join(out))


main()
