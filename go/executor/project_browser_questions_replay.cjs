// Loaded only by the private zoom unit. The caller supplies recorded data and two static builds.
const questionsPolicy = [
  "default-src 'none'; img-src data: blob:; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'none'; frame-ancestors 'none'; form-action 'none'",
  "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self'; worker-src 'none'; manifest-src 'self'; frame-ancestors 'none'; form-action 'none'",
];
const questionsDraft = 'Synthetic Questions comparison draft';
const questionsNames = [
  {root:'.flt148-design', comparison:'.flt148-design', opener:'Открыть сравнение', back:'К вопросу',
    field:'Замечание к варианту', zoom:'Увеличить', choices:'.flt148-side-switch', original:'Открыть оригинал',
    side:'.flt148-side', crop:'.flt148-frame'},
  {root:'[data-question-detail]', comparison:'.qcard-comparison', opener:'Open comparison', back:'Back to question',
    zoom:'Zoom in', choices:'.qcard-comparison-choice', original:'Open original',
    side:'.qcard-comparison-side', crop:'.qcard-comparison-frame'},
];

class QuestionsReplayError extends Error {}
function questionsAssert(value, code) {
  if (!value) throw new QuestionsReplayError(code);
}
const questionsProof = value => questionsSHA(questionsJSON(value));

function questionsDestination(raw) {
  try {
    const url = new URL(raw);
    if (url.origin === origin) return url.pathname === '/api/errors' ? '/api/errors' : 'same-origin';
    return ['data:','blob:'].includes(url.protocol) ? url.protocol : 'external-origin';
  } catch { return 'inline-or-unknown'; }
}

async function questionsTransport(context,page,cdp,build,index,percent) {
  const doc = origin + questionsPath;
  const counts = Object.create(null), records = new Map(), inFlight = new Map(), cspIssues = new Set();
  const bump = code => { counts[code] = (counts[code] ?? 0) + 1; };
  let initial = true;
  const realm = 'fleet-questions-audit';
  await cdp.send('Page.enable');
  await cdp.send('Page.addScriptToEvaluateOnNewDocument',{worldName:realm,source:`{
    const csp = new Map();
    globalThis.readQuestionsCSP = () => [...csp];
    addEventListener('securitypolicyviolation',event => {
      if (!event.isTrusted) return;
      const key = String(event.effectiveDirective) + ' ' + event.blockedURI;
      csp.set(key,(csp.get(key) ?? 0) + 1);
    },true);
  }`});
  await cdp.send('Audits.enable');
  cdp.on('Audits.issueAdded',({issue}) => {
    const detail = issue.details.contentSecurityPolicyIssueDetails;
    if (detail) cspIssues.add(questionsDestination(detail.blockedURL));
  });
  const deny = (route,code) => { bump(code); return route.abort(); };
  // Only a single main-frame document and allowlisted subresources can be fulfilled.
  await context.route('**/*',async route => {
    const req = route.request(), method = req.method(), incoming = new URL(req.url());
    if (incoming.origin !== origin) return deny(route,'external-origin');
    const name = incoming.pathname, target = incoming.href.slice(origin.length);
    let frame;
    try { frame = req.frame(); } catch { return deny(route,'unknown-request'); }
    if (frame !== page.mainFrame() || (target !== name && name !== '/api/stream')) return deny(route,'unknown-request');
    let response, key;
    if (req.isNavigationRequest()) {
      if (!initial || req.url() !== doc || method !== 'GET') return deny(route,'navigation');
      initial = false;
      response = {body:Buffer.from(build.files['index.html'],'base64'),contentType:types['.html'],status:200};
    } else {
      const raw = req.postData();
      let data = null;
      try { if (raw !== null) data = JSON.parse(raw); }
      catch { return deny(route,name === '/api/errors' ? 'error-tunnel' : 'unknown-request'); }
      key = questionsKey(method,target,data);
      response = build.replies.get(key);
      if (!response && method === 'GET' && raw === null) {
        const asset = name.slice(1);
        if (name === '/live' && index === 1 && req.resourceType() === 'fetch')
          response = {body:Buffer.from(build.files['index.html'],'base64'),contentType:types['.html'],status:200};
        else if (/^(?:(?:assets|icons|manifests)\/[-\w./]+|favicon\.ico|sw\.js)$/.test(asset) &&
            Object.hasOwn(build.files,asset))
          response = {body:Buffer.from(build.files[asset],'base64'),contentType:types[path.extname(asset)] ??
            (asset.endsWith('.webmanifest') ? 'application/manifest+json' : 'application/octet-stream'),status:200};
      }
    }
    if (!response) return deny(route,name === '/api/errors' ? 'error-tunnel' : 'unknown-request');
    if (response.op) inFlight.set(req,{key,op:response.op,sha256:response.sha256});
    try {
      await route.fulfill({status:response.status,body:response.body,headers:{'content-type':response.contentType,
        'cache-control':'no-store','content-security-policy':questionsPolicy[index]}});
    } catch { bump('fulfill-failed'); }
  });
  await context.routeWebSocket('**/*',socket => { bump('websocket'); socket.close(); });
  context.on('page',popup => { bump('popup'); void popup.close().catch(()=>{}); });
  page.on('download',download => { bump('download'); void download.cancel().catch(()=>{}); });
  page.on('worker',() => bump('worker'));
  page.on('framenavigated',frame => {
    if (frame !== page.mainFrame() || frame.url() !== doc) bump('navigation');
  });
  page.on('requestfailed',request => { inFlight.delete(request); bump('request-failed'); });
  page.on('requestfinished',request => {
    const record = inFlight.get(request);
    if (!record) return;
    inFlight.delete(request);
    const existing = records.get(record.key);
    records.set(record.key,{op:record.op,requestSha256:questionsSHA(record.key),replySha256:record.sha256,
      count:(existing?.count ?? 0) + 1});
  });
  return {
    checkpoint() {
      questionsAssert(!Object.keys(counts).length && page.url() === doc,'transport-refused');
    },
    async report() {
      const result = await (async () => {
        const {frameTree} = await cdp.send('Page.getFrameTree');
        const {executionContextId} = await cdp.send('Page.createIsolatedWorld',{frameId:frameTree.frame.id,worldName:realm});
        return cdp.send('Runtime.evaluate',{expression:'readQuestionsCSP()',contextId:executionContextId,returnByValue:true});
      })().catch(()=>undefined);
      const violations = result?.result?.value;
      const csp = Object.create(null);
      if (!Array.isArray(violations)) bump('csp-audit-unavailable');
      else for (const [event,count] of violations) {
        const at = event.indexOf(' ');
        const directive = event.slice(0,at);
        const destination = questionsDestination(event.slice(at + 1));
        const classification = /^[a-z-]+$/.test(directive) ? directive : 'unknown';
        const key = classification + ' ' + destination;
        csp[key] = (csp[key] ?? 0) + count;
      }
      let referenceReads = [];
      if (index === 0) {
        const audit = await page.evaluate(() => globalThis.flt148Audit ?? null).catch(()=>null);
        if (!Array.isArray(audit?.reads) || !Array.isArray(audit?.unmatched) || !Array.isArray(audit?.policyViolations)) {
          bump('reference-fixture-audit-unavailable');
        } else {
          const seen = new Map();
          for (const row of audit.reads) {
            const preload = row?.op === 'isolated-shell-preload' && row.path === '/live';
            if (!preload && !questionsRPC(build.fixture,row?.op,row?.request)) {
              bump('reference-fixture-unmapped');
              continue;
            }
            const key = questionsKey(preload ? 'GET' : 'POST',preload ? '/live' : '/api/ops/' + row.op,row.request ?? null);
            const prior = seen.get(key);
            seen.set(key,{op:row.op,requestSha256:questionsSHA(key),count:(prior?.count ?? 0) + 1});
          }
          referenceReads = [...seen.values()];
          if (audit.unmatched.length) counts['reference-fixture-unmatched'] = audit.unmatched.length;
          if (audit.policyViolations.length) counts['reference-fixture-csp'] = audit.policyViolations.length;
          if (!seen.has(build.detailKey)) bump('reference-question-read-missing');
        }
      } else {
        if (!records.has(build.detailKey)) bump('candidate-detail-reply-missing');
        if (percent !== 100 &&
            !['artifact-reference','artifact-candidate'].every(op => [...records.values()].some(row => row.op === op)))
          bump('candidate-image-reply-missing');
      }
      if (inFlight.size) counts['unsettled-replies'] = inFlight.size;
      return {status:Object.keys(counts).length || Object.keys(csp).length || cspIssues.size ? 'failed' : 'clean',
        counts,csp,cspDestinations:[...cspIssues],referenceReads,replies:[...records.values()]};
    },
  };
}

async function questionsUnique(locator) {
  questionsAssert(await locator.count() <= 1,'ambiguous-control');
  try { await locator.waitFor({state:'visible'}); }
  catch (error) {
    questionsAssert(await locator.count() <= 1,'ambiguous-control');
    throw error;
  }
  questionsAssert(await locator.count() === 1,'ambiguous-control');
  return locator;
}

async function questionsFocus(page,locator) {
  const target = await questionsUnique(locator);
  await page.waitForFunction(el => document.activeElement === el,await target.elementHandle());
}

async function questionsTouch(locator,cdp) {
  const target = await questionsUnique(locator);
  const {frameTree} = await cdp.send('Page.getFrameTree');
  const {executionContextId} = await cdp.send('Page.createIsolatedWorld',{
    frameId:frameTree.frame.id,worldName:'fleet-questions-touch',
  });
  const evaluate = async expression => {
    const result = await cdp.send('Runtime.evaluate',{expression,contextId:executionContextId,returnByValue:true});
    questionsAssert(!result.exceptionDetails,'touch-unobservable');
    return result.result.value;
  };
  await cdp.send('Emulation.setTouchEmulationEnabled',{enabled:true,maxTouchPoints:1});
  try {
    await target.click({trial:true});
    const box = await target.boundingBox();
    questionsAssert(box,'touch-unobservable');
    const x = box.x + box.width / 2, y = box.y + box.height / 2;
    const hit = await target.evaluate((el,[x,y]) => el.contains(document.elementFromPoint(x,y)),[x,y]);
    questionsAssert(hit,'touch-target-occluded');
    await evaluate(`(() => {
      const el = document.elementFromPoint(${x},${y}).closest('button');
      const record = globalThis.questionsTouchEvents = {};
      for (const name of ['pointerdown','pointerup']) el.addEventListener(name,event => {
        record[name] = {pointerType:event.pointerType,isTrusted:event.isTrusted};
      },{once:true});
    })()`);
    await cdp.send('Input.dispatchTouchEvent',{type:'touchStart',touchPoints:[{x,y}]});
    await cdp.send('Input.dispatchTouchEvent',{type:'touchEnd',touchPoints:[]});
    const events = await evaluate('questionsTouchEvents');
    questionsAssert(['pointerdown','pointerup'].every(key => events[key]?.pointerType === 'touch' && events[key].isTrusted),
      'touch-untrusted');
    return events;
  } finally {
    await cdp.send('Emulation.setTouchEmulationEnabled',{enabled:false});
  }
}

function questionsImageSHA(url,build,index) {
  if (url.startsWith('data:image/png;base64,') && index === 0)
    return questionsSHA(Buffer.from(url.slice('data:image/png;base64,'.length),'base64'));
  if (index === 1 && url.startsWith(origin + '/')) {
    const reply = build.replies.get(questionsKey('GET',url.slice(origin.length),null));
    if (reply?.op.startsWith('artifact-')) return reply.sha256;
  }
  throw new QuestionsReplayError('unknown-image-source');
}

async function questionsReadImage(image,build,index) {
  // CSS can hide the other side. It still must load the exact original.
  questionsAssert(await image.count() === 1,'ambiguous-image');
  const read = await image.evaluate(async el => {
    await el.decode();
    return {src:el.currentSrc,width:el.naturalWidth,height:el.naturalHeight};
  });
  questionsAssert(read.width > 0 && read.height > 0,'image-not-decoded');
  return {sha256:questionsImageSHA(read.src,build,index),width:read.width,height:read.height};
}

async function questionsActions(page,cdp,build,index,sample,transport,capture) {
  const names = questionsNames[index], root = await questionsUnique(page.locator(names.root));
  const comparison = index === 0 ? root : await questionsUnique(root.locator(names.comparison));
  const button = (scope,name) => scope.getByRole('button',{name,exact:true});
  const opener = button(comparison,names.opener);
  const back = button(comparison,names.back);
  const field = root.getByRole('textbox',{name:names.field ?? 'Request rework: ' + build.decision,exact:true});
  const selected = side => comparison.locator(names.side).and(
    comparison.getByRole('region',{name:build.values[side].label,exact:true,includeHidden:true}));
  const candidate = selected('candidate');
  const zoomIn = button(comparison,names.zoom);
  const original = button(candidate,names.original + ' · ' + build.values.candidate.label);
  const viewport = candidate.locator(names.crop);
  const stage = page.locator('.qiv-stage');
  const image = side => selected(side).locator(names.crop + ' img');
  const scroll = await root.evaluateHandle((el,reference) => {
    if (!reference) return el;
    for (let node = el.parentElement; node; node = node.parentElement)
      if (/^(auto|scroll)$/.test(getComputedStyle(node).overflowY)) return node;
    return document.scrollingElement;
  },index === 0);
  const step = async (name,action) => {
    sample.step = name;
    transport.checkpoint();
    const value = await action();
    sample.steps.push(name);
    return value;
  };
  const ready = async () => {
    await questionsUnique(opener);
    questionsAssert(index === 0 || await opener.getAttribute('aria-expanded') === 'false','opener-state-differs');
    questionsAssert(await page.evaluate(() => Date.now()) === build.fixture.clock &&
      await page.evaluate(() => Intl.DateTimeFormat().resolvedOptions().timeZone) === 'UTC','clock-differs');
    const draft = await (await questionsUnique(field)).inputValue();
    questionsAssert(draft === '','initial-draft-not-empty');
    sample.readbackSha256 = questionsProof({draft,clock:build.fixture.clock,
      text:await comparison.innerText(),scroll:await scroll.evaluate(el=>el.scrollTop)});
  };
  await step('ready',ready);
  if (sample.percent === 100) {
    await capture('compact');
    return;
  }
  const open = async () => { await (await questionsUnique(opener)).click(); await questionsFocus(page,back); };
  await step('expand',open);
  await step('match-input',async () => {
    const tidy = value => value.replace(/\s+/g,' ').trim();
    const exactText = async locator => {
      questionsAssert(await locator.count() === 1,'comparison-fields-ambiguous');
      return tidy(await locator.textContent());
    };
    const title = await exactText(comparison.locator('p > strong'));
    const split = title.lastIndexOf(' · ');
    const scene = split < 0 ? '' : title.slice(0,split);
    const version = split < 0 ? '' : title.slice(split + 3);
    const expected = build.values;
    const expectedGroup = tidy(expected.scene.split('/').at(-1));
    let group, interval, events, errors;
    if (index === 0) {
      questionsAssert(scene === tidy(build.pictures.referenceTitle),'comparison-values-differ');
      const detail = comparison.locator('[data-ui="detail-section"]').filter({has:page.getByRole('button',{name:names.back,exact:true})});
      const heading = (await exactText(detail.locator(':scope > h3'))).split(' · ');
      questionsAssert(heading.length === 3,'comparison-fields-ambiguous');
      [group,events,errors] = heading;
      interval = (await exactText(detail.locator(':scope > p').filter({hasText:/^\d{2}:\d{2}.* UTC(?: · |$)/}))).split(' · ')[0];
    } else {
      questionsAssert(scene === tidy(expected.scene),'comparison-values-differ');
      group = tidy(scene.split('/').at(-1));
      const fields = comparison.locator('.qcard-comparison-context > span');
      questionsAssert(await fields.count() === 3,'comparison-fields-ambiguous');
      [interval,events,errors] = (await fields.allTextContents()).map(tidy);
    }
    const eventCount = Number(events.match(index === 0 ? /^(\d+) событи[йея]$/u : /^(\d+) events$/u)?.[1]);
    const errorCount = Number(errors.match(index === 0 ? /^(\d+) ошиб(?:ок|ка|ки)$/u : /^(\d+) errors$/u)?.[1]);
    questionsAssert(group === expectedGroup && version === tidy(expected.version) && interval === tidy(expected.interval) &&
      eventCount === expected.eventCount && errorCount === expected.errorCount,'comparison-values-differ');
    const images = {};
    const labels = {};
    for (const side of ['reference','candidate']) {
      labels[side] = await exactText(selected(side).locator('h3'));
      questionsAssert(labels[side] === tidy(expected[side].label),'comparison-values-differ');
      images[side] = await questionsReadImage(image(side),build,index);
      questionsAssert(images[side].sha256 === build.pictures[side],'input-image-differs');
    }
    sample.input = {source:index === 0 ? 'embedded' : 'recorded-replies',
      valuesSha256:questionsProof({group,version,interval,eventCount,errorCount,labels}),images};
  });
  await step('draft',async () => {
    const input = await questionsUnique(field);
    await input.fill(questionsDraft);
    questionsAssert(await input.inputValue() === questionsDraft,'draft-not-retained');
  });
  await step('frame-zoom',async () => {
    sample.zoomTouch = await questionsTouch(zoomIn,cdp);
    questionsAssert(await comparison.locator('output').textContent() === '125%','frame-zoom-differs');
  });
  await step('select-side',async () => {
    const choices = comparison.locator(names.choices);
    questionsAssert(await choices.count() <= 1,'ambiguous-side-switch');
    if (await choices.isVisible()) {
      const control = button(choices,build.values.candidate.label);
      sample.sideTouch = await questionsTouch(control,cdp);
      questionsAssert(await candidate.getAttribute('data-current') === 'true','side-did-not-change');
    } else {
      questionsAssert(await selected('reference').isVisible() && await candidate.isVisible(),'candidate-side-unobservable');
      sample.sideTouch = 'two-visible-frames';
    }
  });
  const snapshot = async () => {
    const focus = await page.evaluate(() => document.activeElement?.getAttribute('aria-label') ??
      document.activeElement?.textContent?.trim());
    const pan = await viewport.evaluate(el => [el.scrollLeft,el.scrollTop]);
    const imageProof = await questionsReadImage(image('candidate'),build,index);
    const draft = await field.inputValue();
    return {focus,pan,draftSha256:questionsSHA(draft), scroll:await scroll.evaluate(el=>el.scrollTop),
      side:await candidate.getAttribute('data-current'),scale:await comparison.locator('output').textContent(),
      image:imageProof};
  };
  const originalName = names.original + ' · ' + build.values.candidate.label;
  await step('set-position',async () => {
    const originButton = await questionsUnique(original);
    await originButton.scrollIntoViewIfNeeded();
    await originButton.evaluate(el=>el.focus({preventScroll:true}));
    await scroll.evaluate(el=>{ el.scrollTop = 20; });
    await viewport.evaluate(el=>el.scrollTo(40,40));
    const before = await snapshot();
    questionsAssert(before.focus === originalName && before.scroll === 20 && before.pan.every(value => value === 40) &&
      before.draftSha256 === questionsSHA(questionsDraft),'starting-state-differs');
    sample.before = {...before,focus:'original'};
    if (sample.sideTouch === 'two-visible-frames') {
      const paired = selected('reference').locator(names.crop);
      await page.waitForFunction(({el,pan}) => el.scrollLeft === pan[0] && el.scrollTop === pan[1],
        {el:await paired.elementHandle(),pan:before.pan});
    }
  });
  await capture('expanded');
  await step('open-original',async () => {
    await questionsFocus(page,original);
    await page.keyboard.press('Enter');
    await questionsFocus(page,stage);
    const viewed = await questionsReadImage(stage.locator('img'),build,index);
    questionsAssert(isDeepStrictEqual(viewed,sample.before.image),'viewer-image-differs');
    sample.viewer = {focus:'viewer',image:viewed};
  });
  await capture('viewer');
  await step('return-original',async () => {
    await page.keyboard.press('Escape');
    await stage.waitFor({state:'detached'});
    await questionsFocus(page,original);
    const after = await snapshot();
    questionsAssert(after.focus === originalName,'original-focus-differs');
    after.focus = 'original';
    sample.after = after;
    questionsAssert(isDeepStrictEqual(after,sample.before),'viewer-return-state-differs');
  });
  await step('collapse-reopen',async () => {
    await (await questionsUnique(back)).evaluate(el=>el.focus({preventScroll:true}));
    await questionsFocus(page,back);
    await page.keyboard.press('Enter');
    await questionsFocus(page,opener);
    questionsAssert(await field.inputValue() === questionsDraft,'collapsed-draft-differs');
    await page.keyboard.press('Enter');
    await questionsFocus(page,back);
    const reopened = await snapshot();
    questionsAssert(reopened.focus === names.back,'back-focus-differs');
    reopened.focus = 'back';
    sample.reopened = reopened;
    questionsAssert(isDeepStrictEqual(reopened,{...sample.before,focus:'back'}),'reopened-state-differs');
  });
  await capture('returned');
}

async function questionsSample(build, index, percent) {
  const sample = {percent,interaction:'failed',frames:[],steps:[]};
  let context, profile, transport, page;
  try {
    profile = zoomProfile(percent);
    context = await require(cfg.module).chromium.launchPersistentContext(profile,{
      executablePath:cfg.executable,chromiumSandbox:true,viewport:{width:1440,height:900},
      colorScheme:'dark',reducedMotion:'reduce',timezoneId:'UTC',serviceWorkers:'block',acceptDownloads:false,
      args:['--disable-partial-raster'],
    });
    page = context.pages()[0] ?? await context.newPage();
    const cdp = await context.newCDPSession(page);
    await page.clock.setFixedTime(build.fixture.clock);
    transport = await questionsTransport(context,page,cdp,build,index,percent);
    const response = await page.goto(origin + questionsPath,{waitUntil:'load'});
    questionsAssert(response?.ok(),'document-refused');
    await page.evaluate(() => document.fonts.ready.then(()=>null));
    sample.browser = context.browser()?.version();
    sample.geometry = await page.evaluate(() => ({
      width:innerWidth,height:innerHeight,dpr:devicePixelRatio,scale:visualViewport.scale,
    }));
    questionsAssert(isDeepStrictEqual(sample.geometry,{
      width:144000/percent,height:90000/percent,dpr:percent/100,scale:1,
    }),'native-zoom-differs');
    const capture = async stage => {
      transport.checkpoint();
      await page.evaluate(() => document.fonts.ready.then(()=>null));
      const textGeometry = await page.evaluate(({comparison,side}) => {
        const bounds = selector => [...document.querySelectorAll(selector)].filter(el => el.checkVisibility({
          opacityProperty:true,visibilityProperty:true,
        })).map(el => {
          const {left,top,right,bottom,width,height} = el.getBoundingClientRect();
          return {width,height,visibleWidth:Math.max(0,Math.min(right,innerWidth)-Math.max(left,0)),
            visibleHeight:Math.max(0,Math.min(bottom,innerHeight)-Math.max(top,0))};
        });
        return {comparison:bounds(comparison),headings:bounds(side + ' h3'), controls:bounds(comparison + ' button'),
          viewer:bounds('.qiv-stage')};
      },questionsNames[index]);
      const {data} = await cdp.send('Page.captureScreenshot',{format:'png'});
      sample.frames.push({stage,png:data,textGeometry,sha256:questionsSHA(Buffer.from(data,'base64'))});
    };
    await questionsActions(page,cdp,build,index,sample,transport,capture);
    sample.interaction = 'verified';
  } catch (error) {
    sample.error = error instanceof QuestionsReplayError ? error.message :
      error.name === 'TimeoutError' ? 'interaction-timeout' : 'browser-step-failed';
  } finally {
    try {
      sample.transport = await transport?.report() ?? {status:'unknown'};
    } catch { sample.transport = {status:'unknown'}; }
    try { await context?.close(); }
    finally { if (profile) fs.rmSync(profile,{recursive:true,force:true}); }
  }
  return sample;
}

async function questionsReplay(request,rest) {
  if (cfg.questionsAuthorized !== true || rest.length ||
      !questionsShape(request,['profile','questions','probePort']) || request.profile !== questionsProfile ||
      !Number.isInteger(request.probePort) || request.probePort < 1 || request.probePort > 65535)
    throw new QuestionsReplayError('questions-replay-not-admitted');
  const builds = questionsReplayInputs(request.questions);
  await previewReply(await isolation(request.probePort));
  for (const [index,build] of builds.entries())
    for (const percent of questionsLevels)
      await previewReply({index,sample:await questionsSample(build,index,percent)});
  await previewReply({complete:true});
}
