package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

// Both DOM shapes and all bytes are synthetic. The same recorded detail drives the
// candidate, while the reference renders the fixture values and embedded PNGs.
func browserQuestionsReplayFixture(t *testing.T, root string, negative bool) M {
	t.Helper()
	const route = "/questions/Q-TST-148"
	const id = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const decision = "Review a synthetic pair"
	const interval = "10:00–10:20 UTC"
	const clock = 1893456000000
	comparison := M{"scene": "Runs / Synthetic group", "version": "v1", "interval": interval,
		"eventCount": 12, "errorCount": 3}
	pictureDigests, pictureSources := M{}, M{}
	replies := []M{}
	for idx, side := range []string{"reference", "candidate"} {
		frameID := fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", idx)
		img := image.NewRGBA(image.Rect(0, 0, 144, 90))
		for y := 0; y < 90; y++ {
			for x := 0; x < 144; x++ {
				img.Set(x, y, color.RGBA{uint8(50 * (idx + 1)), uint8(y), uint8(x), 255})
			}
		}
		var buffer bytes.Buffer
		noErr(t, png.Encode(&buffer, img))
		body := base64.StdEncoding.EncodeToString(buffer.Bytes())
		pictureDigests[side] = fmt.Sprintf("%x", sha256.Sum256(buffer.Bytes()))
		pictureSources[side] = "data:image/png;base64," + body
		comparison[side] = M{"label": []string{"Frame A", "Frame C"}[idx], "artifactId": frameID}
		replies = append(replies, M{"method": "GET", "path": "/api/results/" + frameID, "request": nil,
			"status": 200, "contentType": "image/png", "body": body})
	}
	request := M{"questionId": id}
	reply := M{"questions": []M{{"id": id, "code": "Q-TST-148", "text": decision,
		"choiceCard": M{"decision": decision, "options": []M{{"comparison": comparison}}}}}}
	fixture := M{"route": route, "clock": clock, "entities": []M{},
		"responses": []M{{"op": "questions_list", "request": request, "reply": reply}}}
	replies = append(replies, M{"method": "POST", "path": "/api/ops/questions_list", "request": request,
		"status": 200, "contentType": "application/json", "body": reply})

	var builds []string
	for idx, side := range []string{"reference", "candidate"} {
		dir := filepath.Join(root, side)
		noErr(t, os.MkdirAll(dir, 0o700))
		builds = append(builds, dir)
		source := M{"reference": idx == 0, "negative": negative, "request": request}
		if idx == 0 {
			source["embedded"], source["pictures"] = comparison, pictureSources
			source["recorded"] = reply
		}
		write := func(name, value string) { noErr(t, os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600)) }
		write("index.html", questionsSmokeHTML+enc(source)+questionsSmokeScript)
		write("questions-fixture.json", enc(fixture))
		write("questions-pictures.json", enc(pictureDigests))
		if idx == 1 {
			write("replay.json", enc(M{"replies": replies}))
		}
	}
	return M{"profile": "questions-f3-v1", "builds": builds}
}

func browserCheckQuestionsReplay(t *testing.T, root string, report M, negative bool) {
	t.Helper()
	builds := jArr(report, "builds")
	label := "clean"
	if negative {
		label = "negative"
	}
	noErr(t, os.WriteFile(filepath.Join(root, "questions-"+label+".json"), []byte(enc(report)+"\n"), 0o600))
	if len(builds) != 2 || jStr(report, "isolation", "hostLoopback") != "unreachable" {
		t.Fatalf("Questions %s proof missing: %s", label, enc(report))
	}
	if negative {
		reference, candidate := jArr(builds[0], "samples"), jArr(builds[1], "samples")
		if len(reference) != 4 || len(candidate) != 4 || report["status"] != "failed" ||
			jAt(reference[0], "transport", "csp", "connect-src /api/errors") == nil ||
			jStr(reference[1], "error") != "ambiguous-control" ||
			jAt(candidate[0], "transport", "counts", "unknown-request") == nil {
			t.Fatalf("Questions negative controls missing: %s", enc(report))
		}
		return
	}
	if report["status"] != "replayed" {
		t.Fatalf("clean Questions replay failed: %s", enc(report))
	}
	for _, build := range builds {
		samples := jArr(build, "samples")
		if len(samples) != 4 || jStr(samples[3], "reset") != "verified" {
			t.Fatalf("Questions reset missing: %s", enc(build))
		}
		for index, percent := range []int{100, 125, 200, 100} {
			sample := samples[index]
			measure := enc([]any{jAt(sample, "percent"), jAt(sample, "geometry", "width"), jAt(sample, "geometry", "height"),
				jAt(sample, "geometry", "dpr"), jAt(sample, "geometry", "scale")})
			if measure != enc([]any{percent, 144000 / percent, 90000 / percent, float64(percent) / 100, 1}) {
				t.Fatalf("Questions zoom mismatch: %s", measure)
			}
			frames := jArr(sample, "frames")
			if percent != 100 && (len(frames) != 3 || jStr(sample, "after", "focus") != "original" ||
				jStr(sample, "reopened", "focus") != "back" || jStr(sample, "zoomTouch", "pointerdown", "pointerType") != "touch") {
				t.Fatalf("Questions interaction proof missing: %s", enc(sample))
			}
			if percent == 200 && (jStr(sample, "sideTouch", "pointerup", "pointerType") != "touch" ||
				jAt(sample, "sideTouch", "pointerup", "isTrusted") != true) {
				t.Fatalf("Questions side selection proof missing: %s", enc(sample))
			}
			for _, frame := range frames {
				data, err := os.ReadFile(jStr(frame, "path"))
				noErr(t, err)
				if fmt.Sprintf("%x", sha256.Sum256(data)) != jStr(frame, "sha256") {
					t.Fatal("Questions capture digest changed on disk")
				}
			}
		}
	}
}

const questionsSmokeHTML = `<!doctype html><meta charset="utf-8"><style>
body { margin: 0; background: #18242e; color: white; }
[hidden] { display: none !important; }
main { height: 95vh; overflow: auto; padding: 16px; }
button, input { margin: 4px; }
article { min-height: 1500px; }
.pair { display: flex; gap: 10px; }
.pair section { width: 290px; }
.pixels { overflow: auto; height: 100px; }
.pixels img { display: block; width: 100%; }
.switch { display: none; }
@media (max-width: 800px) {
  .switch { display: block; }
  .pair section[data-current="false"] { display: none; }
}
.qiv-stage { position: fixed; inset: 20px; background: #18242e; }
</style><main data-question-detail><article></article></main><script>const data = `

const questionsSmokeScript = `;
(async () => {
  const ref = data.reference;
  const word = (a,b) => ref ? a : b;
  const root = document.querySelector('article');
  if (ref) root.className = 'flt148-design';
  const audit = {reads:[],unmatched:[],policyViolations:[]};
  if (ref) {
    globalThis.flt148Audit = audit;
    addEventListener('securitypolicyviolation',e => audit.policyViolations.push(e.effectiveDirective));
    const nativeFetch = globalThis.fetch;
    globalThis.fetch = (url,options) => {
      if (url !== '/api/ops/questions_list') return nativeFetch(url,options);
      if (options.method !== 'POST' || options.body !== JSON.stringify(data.request))
        throw Error('unmapped synthetic reference read');
      audit.reads.push({op:'questions_list',request:JSON.parse(options.body)});
      return Promise.resolve(Response.json(data.recorded));
    };
  }
  const rpc = op => fetch('/api/ops/' + op,{method:'POST',body:JSON.stringify(data.request)});
  if (data.negative) {
    if (ref) void fetch('/api/errors',{method:'POST',body:'{}'}).catch(()=>{});
    else void rpc('questions_answer').catch(()=>{});
  }
  const reply = (await (await rpc('questions_list')).json()).questions[0];
  const comparison = ref ? data.embedded : reply.choiceCard.options[0].comparison;
  const label = ref ? 'Замечание к варианту' : 'Request rework: ' + reply.choiceCard.decision;
  const {scene,version,interval,eventCount,errorCount} = comparison;
  const control = (text,action) => {
    const button = document.createElement('button');
    button.textContent = text;
    button.onclick = action;
    return button;
  };
  const panel = document.createElement('div');
  panel.className = 'qcard-comparison';
  const note = document.createElement('input');
  note.setAttribute('aria-label',label);
  root.append(panel,note);
  const openLabel = word('Открыть сравнение','Open comparison');
  const opener = control(openLabel,() => setOpen(true));
  opener.setAttribute('aria-expanded','false');
  const expanded = document.createElement('div');
  expanded.textContent = scene + ' · ' + version + ' · ' + interval + ' · ' +
    eventCount + word(' событий',' events') + ' · ' + errorCount + word(' ошибки',' errors');
  const back = control(word('К вопросу','Back to question'),() => setOpen(false));
  const output = document.createElement('output');
  output.textContent = '100%';
  const images = {}, panes = {}, cards = {};
  const zoom = control(word('Увеличить','Zoom in'),() => {
    output.textContent = '125%';
    Object.values(images).forEach(img => { img.style.width = '125%'; });
  });
  const make = (name,cls) => Object.assign(document.createElement(name),{className:cls});
  const choices = make('div','switch ' + word('flt148-side-switch','qcard-comparison-choice'));
  const pair = make('div','pair');
  const select = side => Object.keys(cards).forEach(name => { cards[name].dataset.current = String(name === side); });
  for (const side of ['reference','candidate']) {
    const record = comparison[side];
    choices.append(control(record.label,() => select(side)));
    const card = cards[side] = make('section',word('flt148-side','qcard-comparison-side'));
    card.setAttribute('aria-label',record.label);
    const title = make('h3','');
    title.textContent = record.label;
    const pane = panes[side] = make('div','pixels ' + word('flt148-frame','qcard-comparison-frame'));
    pane.onscroll = () => {
      if (!pane.clientWidth) return;
      for (const sibling of Object.values(panes))
        if (sibling !== pane && sibling.clientWidth) sibling.scrollTo(pane.scrollLeft,pane.scrollTop);
    };
    const img = images[side] = document.createElement('img');
    img.dataset.src = ref ? data.pictures[side] : '/api/results/' + record.artifactId;
    pane.append(img);
    const original = control(word('Открыть оригинал','Open original'),() => {
      const stage = make('div','qiv-stage');
      stage.tabIndex = 0;
      stage.append(img.cloneNode());
      stage.onkeydown = event => {
        if (event.key === 'Escape') {
          stage.remove();
          original.focus({preventScroll:true});
        }
      };
      document.body.append(stage);
      stage.focus({preventScroll:true});
    });
    original.setAttribute('aria-label',original.textContent + ' · ' + record.label);
    card.append(title,pane,original);
    pair.append(card);
  }
  select('reference');
  expanded.append(back,output,zoom,choices,pair);
  panel.append(opener,expanded);
  const port = document.querySelector('main');
  let saved = 0, pan = [0,0];
  function setOpen(open) {
    if (!open) {
      const visible = Object.values(panes).find(pane => pane.clientWidth);
      if (visible) pan = [visible.scrollLeft, visible.scrollTop];
    }
    expanded.hidden = !open;
    opener.hidden = open;
    panel.dataset.designReview = open ? 'open' : 'closed';
    if (open) {
      for (const img of Object.values(images))
        if (!img.src) img.src = img.dataset.src;
      for (const pane of Object.values(panes))
        if (pane.clientWidth) pane.scrollTo(...pan);
      port.scrollTop = saved;
      back.focus({preventScroll:true});
    } else {
      saved = port.scrollTop;
      opener.focus({preventScroll:true});
      port.scrollTop = 0;
    }
  }
  setOpen(false);
  if (ref && data.negative && innerWidth === 1152) panel.append(control(openLabel,()=>{}));
})().catch(error => { document.body.textContent = error.message; });
</script>`
