#!/usr/bin/env python3
"""규격 사례(cases.json)를 서버 하나에 돌린다. 표준 라이브러리만 쓴다(DB 확인은 psql).

  run.py --server go|java --base http://localhost:18081 --db postgres://user:pw@host:port/dbname [--cases cases.json]

사례 형식과 "알려진 차이"는 README.md. 종료 코드: 0 = 통과(알려진 차이는 통과로 친다), 1 = 어긋남 또는 낡은 표시.
"""
import argparse, json, re, subprocess, sys, urllib.error, urllib.request

VAR = re.compile(r"\{\{(\w+)\}\}")


def fill(v, vars_):
    if isinstance(v, str):
        return VAR.sub(lambda m: str(vars_[m.group(1)]), v)
    if isinstance(v, list):
        return [fill(x, vars_) for x in v]
    if isinstance(v, dict):
        return {k: fill(x, vars_) for k, x in v.items()}
    return v


def subset(want, got, path="$"):
    """want가 got의 부분집합이면 빈 목록, 아니면 어긋난 곳의 설명. 목록은 길이와 순서가 같아야 한다."""
    if isinstance(want, dict):
        if not isinstance(got, dict):
            return [f"{path}: 객체여야 하는데 {json.dumps(got, ensure_ascii=False)}"]
        out = []
        for k, w in want.items():
            if k not in got:
                out.append(f"{path}.{k}: 칸이 없다(기대 {json.dumps(w, ensure_ascii=False)})")
            else:
                out += subset(w, got[k], f"{path}.{k}")
        return out
    if isinstance(want, list):
        if not isinstance(got, list):
            return [f"{path}: 목록이어야 하는데 {json.dumps(got, ensure_ascii=False)}"]
        if len(want) != len(got):
            return [f"{path}: 길이 기대 {len(want)}, 실제 {len(got)}"]
        out = []
        for i, (w, g) in enumerate(zip(want, got)):
            out += subset(w, g, f"{path}[{i}]")
        return out
    return [] if want == got else [f"{path}: 기대 {json.dumps(want, ensure_ascii=False)}, 실제 {json.dumps(got, ensure_ascii=False)}"]


def http(base, req):
    headers = {"Content-Type": "application/json"}
    if "user" in req:
        headers["X-User"] = str(req["user"])
    data = json.dumps(req["body"]).encode() if "body" in req else None
    r = urllib.request.Request(base + req["path"], data=data, method=req["method"], headers=headers)
    try:
        with urllib.request.urlopen(r, timeout=30) as resp:
            code, raw = resp.status, resp.read()
    except urllib.error.HTTPError as e:
        code, raw = e.code, e.read()
    try:
        body = json.loads(raw) if raw else None
    except ValueError:
        body = None
    return code, body


def psql(db, sql):
    p = subprocess.run(["psql", db, "-AtX", "-F", "|", "-c", sql], capture_output=True, text=True, timeout=30)
    if p.returncode != 0:
        raise RuntimeError(p.stderr.strip())
    return [line.split("|") for line in p.stdout.splitlines()]


def run_step(step, base, db, vars_):
    """어긋난 곳의 설명 목록을 돌려준다(비어 있으면 통과)."""
    req = fill(step["request"], vars_)
    code, body = http(base, req)
    problems = []
    want = step.get("expect", {})
    if "status" in want and want["status"] != code:
        problems.append(f"상태 기대 {want['status']}, 실제 {code} 본문 {json.dumps(body, ensure_ascii=False)[:300]}")
    elif "json" in want:
        problems += subset(fill(want["json"], vars_), body)
    for name, field in step.get("capture", {}).items():
        if isinstance(body, dict) and field in body:
            vars_[name] = body[field]
        else:
            problems.append(f"capture {field}: 응답에 없다")
    for check in step.get("db", []):
        sql = fill(check["sql"], vars_)
        try:
            rows = psql(db, sql)
        except RuntimeError as e:
            problems.append(f"DB 확인 실패 {sql}: {e}")
            continue
        if rows != check["expect"]:
            problems.append(f"DB 기대 {check['expect']}, 실제 {rows} ({sql})")
    return problems


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--server", required=True)
    ap.add_argument("--base", required=True)
    ap.add_argument("--db", required=True)
    ap.add_argument("--cases", default=__file__.rsplit("/", 1)[0] + "/cases.json")
    ap.add_argument("--report", help="결과를 JSON으로 적을 파일")
    a = ap.parse_args()
    cases = json.load(open(a.cases))

    results, fails, known, stale = [], 0, 0, 0
    for sc in cases["scenarios"]:
        vars_ = {}
        for i, step in enumerate(sc["steps"], 1):
            label = f"{sc['name']} / {i}. {step['name']}"
            diff = next((d for d in step.get("knownDifferences", []) if d["server"] == a.server), None)
            problems = run_step(step, a.base, a.db, vars_)
            if diff and problems:
                known += 1; status = "known"
                print(f"알려진 차이  {label}\n    이유: {diff['reason']}\n    실제: {'; '.join(problems)}")
            elif diff:
                stale += 1; status = "stale"
                print(f"낡은 표시    {label}: 알려진 차이로 적었는데 통과한다. 표시를 지운다\n    이유였던 것: {diff['reason']}")
            elif problems:
                fails += 1; status = "fail"
                print(f"어긋남      {label}\n    " + "\n    ".join(problems))
            else:
                status = "pass"
                print(f"통과        {label}")
            results.append({"scenario": sc["name"], "step": step["name"], "status": status, "problems": problems})
    print(f"\n{a.server}: 통과 {sum(r['status']=='pass' for r in results)}, 알려진 차이 {known}, 어긋남 {fails}, 낡은 표시 {stale}")
    if a.report:
        json.dump(results, open(a.report, "w"), ensure_ascii=False, indent=1)
    sys.exit(1 if fails or stale else 0)


if __name__ == "__main__":
    main()
