"""Sustained-load gate for the pacer (7ku acceptance).

Rates are computed over the ACTUAL completion span (first admit -> last admit),
not the issue window: the script issues for N seconds then waits for every
in-flight request, and dividing by the issue window understates the span by
roughly the queueing depth.

Metrics note (traced in pacer.go Wait()): admitted_total counts requests that
needed NO wait; delayed_total counts requests that waited. They are mutually
exclusive, so "admitted_total delta" is not a throughput number.
"""
import json, shutil, subprocess, sys, threading, time, statistics
import urllib.request, urllib.error

TARGET_RPM = float(sys.argv[1]) if len(sys.argv) > 1 else 10.0
DURATION_S = int(sys.argv[2])   if len(sys.argv) > 2 else 600
LABEL      = sys.argv[3] if len(sys.argv) > 3 else "run"
URL   = "http://127.0.0.1:11436/v1/embeddings"
METR  = "http://127.0.0.1:11436/metrics"
MODEL = "BAAI/bge-m3"
IN_CONTAINER = shutil.which("docker") is None

def _raw():
    if IN_CONTAINER:
        with urllib.request.urlopen(METR, timeout=5) as r: return r.read().decode()
    return subprocess.run(["docker","exec","grepai-engine","sh","-c",
        "curl -fsS --max-time 3 http://127.0.0.1:11436/metrics"],
        capture_output=True, text=True).stdout

def metrics():
    d={}
    for line in _raw().splitlines():
        if line.startswith("#") or not line.strip(): continue
        p=line.split()
        if len(p)==2: d.setdefault(p[0],p[1])
    return d

def one(i):
    body=json.dumps({"model":MODEL,"input":[f"pacer load probe {i} {time.time_ns()}"]}).encode()
    req=urllib.request.Request(URL,data=body,headers={"Content-Type":"application/json"})
    t0=time.time()
    try:
        with urllib.request.urlopen(req,timeout=600) as r: r.read(); return ("ok",time.time()-t0,r.status)
    except urllib.error.HTTPError as e: return ("http",time.time()-t0,e.code)
    except Exception as e: return ("err",time.time()-t0,str(e)[:60])

before=metrics(); res=[]; lock=threading.Lock()
n=max(1,int(TARGET_RPM*DURATION_S/60)); interval=DURATION_S/n

def worker(i):
    r=one(i)
    with lock: res.append((r,time.time()))

threads=[]; t_issue0=time.time(); t_end=t_issue0+DURATION_S
i=0
while time.time()<t_end:
    t=threading.Thread(target=worker,args=(i,)); t.start(); threads.append(t); i+=1
    time.sleep(interval)
for t in threads: t.join()
t_all=time.time()

after=metrics()
ok=[x for x in res if x[0][0]=="ok"]; http=[x for x in res if x[0][0]=="http"]; err=[x for x in res if x[0][0]=="err"]
adm=sorted(x[1] for x in ok)
span=(adm[-1]-adm[0]) if len(adm)>1 else 0
gaps=[b-a for a,b in zip(adm,adm[1:])]
lat=sorted(x[0][1] for x in ok)
def pct(v,p): return v[min(len(v)-1,int(len(v)*p))] if v else float("nan")
eff=after.get("grepai_adapter_pacer_effective_rpm","?")

print(f"\n=== [{LABEL}] target {TARGET_RPM:.0f}/min for {DURATION_S}s -> {n} issued ===")
print(f"  ok={len(ok)}  http={len(http)} codes={sorted(set(x[0][2] for x in http))}  err={len(err)}")
if span>0:
    print(f"  ADMITTED RATE {len(ok)/span*60:.1f}/min over admit span {span:.0f}s   (ceiling {eff}/min)")
if gaps:
    print(f"  spacing median={statistics.median(gaps)*1000:.0f}ms min={min(gaps)*1000:.0f}ms max={max(gaps)*1000:.0f}ms")
    print(f"          ceiling slot = {60000/int(eff):.0f}ms + jitter (<=10%)")
if lat: print(f"  latency p50={pct(lat,.5):.1f}s p90={pct(lat,.9):.1f}s max={max(lat):.1f}s")
for k in ["delayed_total","would_delay_total","429_total","backoff"]:
    kk="grepai_adapter_pacer_"+k
    print(f"  {k:20} {before.get(kk,'-'):>7} -> {after.get(kk,'-')}")
json.dump({"label":LABEL,"issued":n,"ok":len(ok),"http503":sum(1 for x in http if x[0][2]==503),
  "admit_rate_per_min":round(len(ok)/span*60,1) if span else None,
  "median_spacing_ms":round(statistics.median(gaps)*1000) if gaps else None,
  "effective_rpm":eff,"duration_s":DURATION_S,"target_rpm":TARGET_RPM},
  open("/tmp/pacer-result-%s.json"%LABEL,"w"),indent=2)
print(f"  -> /tmp/pacer-result-{LABEL}.json")
