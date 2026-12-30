"""Independent, fail-closed join of PG, SQLite, process and useful work evidence."""
import json
import pathlib
import sys
from datetime import datetime


if not __debug__ or sys.version_info<(3,10):
    raise SystemExit('assertions required')
root = pathlib.Path(sys.argv[1])
def read(name):
    return (root/name).read_text(encoding="utf-8").strip()
def events(name):
    return [json.loads(line) for line in read(name).splitlines()]
def ns(value):
    stamp = datetime.fromisoformat(value.replace("Z", "+00:00"))
    fraction = value.removesuffix("Z").partition(".")[2].ljust(9, "0")
    return int(stamp.replace(microsecond=0).timestamp()) * 1_000_000_000 + int(fraction)
def lines(name):
    return read(name).splitlines()
def stats(value):
    return {key:int(number) for key,number in (line.split() for line in value.splitlines())}
def work(label):
    return [(int(row.split()[0]),row.split()[1]) for row in lines(label+'.work')]
host='mixed-linux'
logs=events('events.ndjson')
obs=events('meters.ndjson')
capacity=json.loads(read('capacity.json'))

mode = sys.argv[2]
assert mode in ("mixed", "single", "disabled")
assert not any(root.glob("*.failed"))
assert not any((root/name).exists() for name in ("timed-out", "cleanup-unknown"))
cleanup = dict(line.split("=", 1) for line in lines("cleanup"))
assert cleanup["inspection"] == "ok" and cleanup["fixtureExit"] == "0"
assert cleanup["scopes"] == cleanup["leftovers"] == ""
assert cleanup["controllerPgData"] == cleanup["APgData"] == "absent"
if mode == "mixed":
    assert cleanup["CPgData"] == "absent"

# The final inventory must cover the kernel scope of every witnessed launch.
scopes = {row["scope"] for frame in obs for row in frame["reservations"] if row["pid"]}
final_scopes = [json.loads(line) for line in lines("scope-cleanup.ndjson")]
assert len(final_scopes) == len(scopes) and {r["scope"] for r in final_scopes} == scopes
for row in final_scopes:
    if row["state"] == "observed":
        assert stats(row["events"])["populated"] == 0
    else:
        assert row["state"] == "absent" and row["errno"] == 2

if mode != "mixed":
    assert len(lines("A.launch")) == 1 and work("A") and work("B")
    assert ns(read("B.closed")) > work("B")[-1][0]
    rows = obs[-1]["reservations"]
    assert all(r["state"] == "released" for r in rows)
    outcome = {"revision": read("commit"), "mode": mode}
    if mode == "disabled":
        assert not rows and not logs and not read("wait.ndjson")
        assert work("A")[0][0] < work("B")[0][0] < work("A")[-1][0], "disabled control did not violate the one-place invariant"
        outcome["onePlaceInvariant"] = "rejected"
    else:
        ids = {}
        for event in logs:
            entry = event["entry"]
            ids.setdefault(entry["Execution"], set()).add((entry["ID"], entry["Generation"]))
        assert set(ids) == {"runA", "runB"} and all(len(keys) == 1 for keys in ids.values())
        a, b = (next(iter(ids["run"+label])) for label in "AB")
        busy = [event for event in logs if event["entry"]["Execution"] == "runB"
                and event["entry"]["Reason"] == "busy"]
        assert busy
        settled_a = next(event for event in logs if event["entry"]["Execution"] == "runA" and event["entry"]["State"] == "settled")
        granted_b = next(event for event in logs if event["entry"]["Execution"] == "runB" and event["entry"]["State"] == "granted")
        assert busy[0]["seq"] < settled_a["seq"] < granted_b["seq"]
        launches = [row for row in rows if row["pid"]]
        assert {(r["id"], r["generation"]) for r in launches} == {a, b} and len(launches) == 2
        assert all(sum("memory.current" in r for r in sample["reservations"]) <= 1 for sample in obs)
        assert ns(granted_b["at"]) <= work("B")[0][0]
        outcome.update(busy=busy[0], released=settled_a, granted=granted_b)
    print(json.dumps(outcome, indent=2))
    sys.exit(0)

assert all(not (root/(n+".failed")).exists() for n in "ABC")
assert all(not (root/name).exists() for name in ('timed-out','cleanup-unknown','failed','METER.failed'))
assert len(obs)>2 and 'live=0 unreleased=0' in read('drained')
assert all(x['seq'] < y['seq'] for x,y in zip(logs,logs[1:]))
assert all(x['monoNs'] < y['monoNs'] and ns(x['utc']) < ns(y['utc']) for x,y in zip(obs,obs[1:])), 'clock discontinuity'
assert ns(read("B.disconnected")) <= ns(obs[-1]["utc"])
assert capacity["free"] > capacity["pgBytes"] + capacity["chromeBytes"]
keys={}
grant={}
settled={}
denied=[]
tickets=set()
for row in logs:
    e=row['entry']
    label=e['Execution'].removeprefix('run')
    assert label in ('A','B','C') and len(e['Hosts'])==1 and e['OriginHost']==host
    identity=(e['ID'],e['Generation'],e['Continuation'])
    assert all(identity) and keys.setdefault(label,identity)==identity
    demand=e['Hosts'][host]
    assert demand['Bytes']==capacity['chromeBytes' if label=='B' else 'pgBytes'] and not demand['Unknown']
    if e['State']=='granted':
        grant.setdefault(label,row['seq'])
        tickets.add((label,e['Round']))
    if e['State']=='settled':
        assert e['Released'][host] and e['OriginLaunchRecorded']
        settled.setdefault(label,row['seq'])
    if label=='C' and e['Reason']=='busy' and (e.get('Responses') or {}).get(host,{}).get('Result')=='busy':
        response=e['Responses'][host]
        assert response['Remaining'] < demand['Bytes'] <= response['Free']
        denied.append(row)
assert len(keys)==3 and len(set(keys.values()))==3 and len(tickets)==3
assert any(r['entry']['Execution'] == 'runB' and r['entry']['Stop'] and r['entry']['State'] == 'draining'
           and ns(r['at']) >= ns(read('B.disconnected')) for r in logs)
assert max(grant['A'],grant['B'])<denied[0]['seq']<settled['A']<grant['C']<min(settled['B'],settled['C'])
assert denied[0]['entry']['Round']<next(r for label,r in tickets if label=='C')
labels={key[0]:label for label,key in keys.items()}
reservations=obs[-1]['reservations']
final=[r for r in reservations if r['pid']]
assert all(r['state']=='released' for r in reservations)
assert set(labels)=={r['id'] for r in reservations}
assert all(r['generation']==keys[labels[r['id']]][1] for r in reservations)
assert len({(r['pid'],r['identity']) for r in final})==3
assert any(r['id']==keys['C'][0] and r['round']==denied[0]['entry']['Round'] and not r['pid'] and r['answer']['Result']=='busy' for r in reservations)
assert len(final)==3 and len({r['scope'] for r in final})==3
bylabel={labels[r['id']]:r for r in final}
for n,row in bylabel.items():
    assert row['state']=='released' and row['pid']>0 and row['identity'] and row['answer']['Result']=='prepared'
    assert (n,row['round']) in tickets and row['generation']==keys[n][1]
    assert row['intentMs']<=row['changeMs'] and row['intentMs']>0
    assert row['scope'].startswith('fleet-run-')
assert bylabel['A']['changeMs'] <= bylabel['C']['intentMs']
assert bylabel['C']['intentMs'] <= bylabel['B']['changeMs']
assert work('B')[-1][0] <= ns(read("B.disconnected")) <= bylabel['B']['changeMs']*1_000_000+999_999
# Independent readback of the coordinator's actual persisted wait, including its
# silent continuation as one durable request. No fake starts on cleanup.
holds=events('wait.ndjson')
assert len(holds)>=3 and len({r['pid'] for r in holds})==1
assert all((w["request"],w["generation"],w["execution"],w["host"],w["group"],w['busySeq'])==
           (keys['C'][0],keys['C'][1],'runC',host,'mixed',denied[0]['seq']) for w in holds)
assert all(ns(w['observedAt'])<ns(z['observedAt']) for w,z in zip(holds,holds[1:]))
assert all(w['resumedAt'] is None for w in holds[:-1]) and holds[-1]['resumedAt']
assert ns(denied[0]['at']) <= ns(holds[0]['observedAt']) < int(read("A.end_ns"))
assert int(read("A.end_ns")) < ns(holds[-1]['resumedAt']) <= ns(holds[-1]['observedAt'])
assert ns(holds[-2]['observedAt']) < ns(holds[-1]['resumedAt'])
assert ns(holds[-1]['resumedAt']) <= int(read("C.launch").split()[0])
assert int(read("C.busy"))==denied[0]['seq']
# Same execution, owner, registered root and blocked scratch child. The tiny
# mode poll has a separate nonce but must not create a second admission.
heavy=json.loads(read("C.heavy"))
owner=json.loads(read("C.light.owner"))
client=json.loads(read("C.light.client"))
post=int(read("C.light.post"))
assert (heavy["request"],heavy["generation"])==keys['C'][:2]
assert heavy["request"]==keys['C'][2]
assert heavy["execution"]==owner["execution"]=="runC" and heavy["host"]==owner["host"]==host
for field in ("peer","peerID","owner","ownerID"):
    assert heavy[field]==owner[field]==client[field] and heavy[field]
for field in ("busySeq","modeID","modeGeneration"):
    assert owner[field]==client[field] and owner[field]
assert owner['busySeq']==denied[0]['seq'] and owner['modeGeneration']==1
assert owner['modeID'] not in labels and owner['waitingNs']>0
assert (heavy['heavyPeer'],heavy['heavyPeerID'])==(client['launcher'],client['launcherID'])
assert len({client['peer'], client['owner'], client['launcher']})==3
assert min(client['peer'],client['owner'],client['launcher'])>1 and client['launcherID']
assert all(r['enabled'] is True and r['ticketed'] is False for r in (client,owner))
assert heavy['requestNs'] < ns(denied[0]['at'])
assert ns(holds[0]['observedAt']) < client['startNs'] <= owner['responseNs'] <= client['receivedNs'] < post < int(read('A.end_ns'))
assert client['receivedNs']-client['startNs'] <= 5_000_000_000
# PG emits microseconds. Join the post-query integer without float timestamps.
def pg_ns(w):
    stamp=datetime.fromisoformat(w['observedAt'].replace('Z','+00:00'))
    return int(stamp.replace(microsecond=0).timestamp())*1_000_000_000+stamp.microsecond*1000
assert sum(pg_ns(w)==post and w['resumedAt'] is None for w in holds)==1
assert not (root/'C.failed').exists()
light=dict(request=heavy,fromOwner=owner,decoded=client,postWaitNs=post,
           elapsedUs=(client['receivedNs']-client['startNs'])/1000)

# The prepare overlay samples inside the SQLite writer fence. Join a committed
# event and row to every marker, then independently recompute budget.go byte for byte.
def ticket(value):
    return (value['ID'],value['Generation'],value['Round'])
def journal_key(r):
    return (r['id'],r['generation'],r['round'])
byticket={journal_key(r):r for r in reservations}
assert len(byticket)==len(reservations)
snapshots=events("fence.ndjson")
assert len(snapshots)==len(byticket)
fence={ticket(s['ticket']):s for s in snapshots}
assert len(snapshots)==len(fence) and set(fence)==set(byticket)
charge_reads = {}
for observation in events("charges.ndjson"):
    key = (observation["at"], ticket(observation["ticket"]))
    assert key not in charge_reads
    charge_reads[key] = observation
for identity,sample in fence.items():
    demand=sample['demand']
    assert demand==byticket[identity]['demand'] and not demand['Unknown'] and demand['Bytes']>0
    assert ns(sample["observed"])<=ns(sample["at"])<=ns(sample["observed"])+sample["maxAgeNs"]+1000
    assert sample['maxAgeNs']>0 and (sample['ceiling']==0 or demand['Bytes']<=sample['ceiling'])
    free=sample['free']
    remaining=free
    seen=set()
    credited_scopes=set()
    for live in sample['live']:
        binding=ticket(live['ticket'])
        assert binding!=identity and binding not in seen and binding in byticket
        seen.add(binding)
        assert byticket[binding]['demand']['Bytes']==live['bytes'] and not live['unknown']
        assert live['before']==remaining and live['charged']>=0
        observation = charge_reads.get((sample["observed"], binding))
        if live["charged"]:
            assert observation and observation["before"] and observation["before"] == observation["after"]
            assert observation["owners"] == 1 and observation["scope"] not in credited_scopes
            assert observation["scope"] == byticket[binding]["scope"]
            assert live["charged"] == min(observation["first"], observation["last"])
            credited_scopes.add(observation["scope"])
        pending=live['bytes']-min(live['bytes'],live['charged'])
        remaining-=min(remaining,pending)
        assert live['after']==remaining
    answer=sample['answer']
    assert answer==byticket[identity]['answer'] and answer['Free']==free
    assert remaining==sample['remaining']==answer['Remaining']
    assert answer['Result']==('prepared' if demand['Bytes']<=remaining else 'busy')
    # Match the host report retained at the coordinator across transport truncation.
    found=False
    for event in logs:
        entry=event['entry']
        reply=(entry.get('Responses') or {}).get(host,{})
        if ticket(entry)==identity and reply and reply['Result']==answer['Result']:
            assert reply['Free']==free and reply['Remaining']==remaining
            found=True
    assert found
first=ticket(denied[0]['entry'])
assert all(r["charged"] > 0 for r in fence[first]["live"])
assert {ticket(live['ticket']) for live in fence[first]['live']}=={journal_key(bylabel[n]) for n in 'AB'}
assert {ticket(live['ticket']) for live in fence[journal_key(bylabel['C'])]['live']}=={journal_key(bylabel["B"])}
assert not (root/"METER.failed").exists()
for role in ('A','C'):
    assert len(lines(role+'.launch'))==1
    assert read(role+'.cgroup').endswith('/'+bylabel[role]['scope'])
    assert all(value.split('|')[-1]=='5000050000' for _,value in work(role))
    assert int(read(role+'.launch').split()[1])>0
    assert len({value.split('|')[0] for _,value in work(role)})==len(work(role))
    assert read(role+'.pgdir') and cleanup[role+'PgData'] == 'absent'
assert len(work('C'))==1 and len(work('A'))>=4
assert read('A.socket')!=read('C.socket')
assert len(work('B'))>=4 and all(int(x[1])<int(y[1]) for x,y in zip(work('B'),work('B')[1:]))
busy=ns(denied[0]['at'])
end=int(read('A.end_ns'))
overlap=[s for s in obs if busy<ns(s['utc'])<end]
assert overlap and overlap[-1]['monoNs']-overlap[0]['monoNs']>=1_000_000_000
for n in ('A','B'):
    assert len([stamp for stamp,result in work(n) if busy<stamp<end])>=3
assert not any(stamp<end for stamp,result in work('C'))
assert int(read("C.launch").split()[0])>=end
assert ns(denied[0]['at'])<=end
assert bylabel['C']['intentMs']*1_000_000 >= end-1_000_000
assert all(grant[name]<settled[name] for name in ('A','B','C'))
assert any(stamp>=work('C')[0][0] for stamp,_ in work('B'))
for event in denied:
    assert event['entry']['ID']==keys['C'][0]
    assert event['entry']['Continuation']==keys['C'][2]
    assert event['entry']['Generation']==keys['C'][1]
for s in overlap:
    group={labels[r['id']]:r for r in s['reservations'] if r['pid']}
    assert set(group)=={'A','B'}
    for name in ('A','B'):
        r=group[name]
        assert r['state']=='start-intent' and r['cgroup.procs']
        assert r['identity']==bylabel[name]['identity'] and r['scope']==bylabel[name]['scope']
        assert not stats(r['memory.events'])['oom_kill']
        assert int(r['memory.current'])>0
        assert {'postgres', 'admission-go'} <= set(r.get('comm', [])) if name=='A' else any('chrome' in p.lower() or 'chromium' in p.lower() for p in r.get('comm',[]))
progress={}
for name in ('A','B','C'):
    observed=[r for s in obs for r in s['reservations'] if r['id']==keys[name][0] and 'memory.current' in r]
    assert observed and all(r.get("memory.peak","").isdigit() for r in observed) and not any(stats(r['memory.events'])['oom_kill'] for r in observed)
    samples=[r for s in overlap for r in s['reservations'] if r['id']==keys[name][0] and r['pid']]
    cpu=[stats(r['cpu.stat'])['usage_usec'] for r in samples]
    if name in ('A','B'):
        assert cpu[-1]>cpu[0]
    progress[name]=dict(identity=keys[name],scope=bylabel[name]['scope'],pid=bylabel[name]['pid'],
        generation=bylabel[name]['generation'],round=bylabel[name]['round'],processIdentity=bylabel[name]['identity'],
        grantSeq=grant[name],settledSeq=settled[name],demand=bylabel[name]['demand'],
        estimateToObservedRatio=round(bylabel[name]['demand']['Bytes']/max(int(s['memory.current']) for s in observed),3),
        peakAvailable=any(s.get("memory.peak","").isdigit() for s in observed),
        peakObserved=max(int(r['memory.current']) for r in observed),
        peakAnon=max(stats(r['memory.stat'])['anon'] for r in observed),
        kernelPeak=max([int(r['memory.peak']) for r in observed if r.get('memory.peak','').isdigit()],default=None),
        cpuProgressUs=cpu[-1]-cpu[0] if cpu else None,
        workWhileBlocked=sum(1 for stamp,_ in work(name) if busy<stamp<end))
for sample in obs:
    for row in sample['reservations']:
        assert row['id'] in labels
# The local model has two independent one-place queues. Feed it the same
# two acquisitions and late requests, with no speculative reordering.
parents = {"A": ("scratch-pg", "chrome"), "B": ("chrome", "scratch-pg")}
local_owners = {held: label for label, (held, _) in parents.items()}
local_waits = {label: local_owners[late] for label, (_, late) in parents.items()}
assert local_waits == {"A": "B", "B": "A"}
order = {}
for label, (held, late) in parents.items():
    at, observed_late, code, group = read(label+".order").split()
    assert observed_late == late and int(code) != 0
    assert "nested heavy command exceeds its enclosing reservation" in read(label+".order.reply")
    assert group.endswith("/"+bylabel[label]["scope"])
    assert busy < int(at) < end
    assert any(int(at) < stamp < end for stamp, _ in work(label))
    assert not (root/(label+".unexpected-start")).exists()
    order[label] = dict(held=held, late=late, observedNs=int(at), decision="refused", partialAdditionalHold=False,
                        localQueueWaitsFor=local_waits[label])
out=dict(revision=read('commit'),scope='isolated overlay, one Linux user manager, one host, local Chromium',
         declared='case-specific conservative envelopes, not calibration of installed demand estimates',
         bootHash=read('boot-hash'),capacity=capacity,order=order,
         privateWait=[holds[0],holds[-1]],ownerProbe=light,hostFence=fence[first],
         standaloneCase='caller-declared 56/21/56 percent only; no claim about deployment bytes',
         peakLimit='memory.peak is kernel-reported up to the last read inside a live scope; eventual close peaks can be missing', busySeq=denied[0]['seq'],busyObservation=denied[0]['entry']['Responses'][host],
         overlapMs=(overlap[-1]['monoNs']-overlap[0]['monoNs'])/1e6,measurements=progress,
         naturalCompetitionOnInstalledFleet='unverified',remoteBrowser='unverified')
(root/'review.json').write_text(json.dumps(out,indent=2)+'\n')
print(json.dumps(out))
