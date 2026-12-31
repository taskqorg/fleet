import { runCaption } from "./observations.ts";
// Atlas 02 geometry from the selected renderer. Rendering state and caches are private to each mounted map.
import { channelName, dayMs, familyTone, grammar, key as groupKey, outcomes, tone } from "./model.ts";
import {
  tau,
  sky,
  muted,
  ink,
  red,
  bg,
  circle,
  ring,
  text,
  group,
  diamond,
  svg,
  num,
  curve,
  limit,
  van,
  hash,
  mix,
  polar,
  poly,
  esc as escaped,
} from "./svg.js";

let mapId = 0;
const checkpointKey = "atlas-run-layout-v1";
// Maximum observations in one reply: 800 History and 2,000 from each span source.
const checkpointSlotLimit = 4800;
const fail = (r) => r.outcome === "error";
const denied = (r) => r.outcome === "refused";
const cancelled = (r) => r.outcome === "cancelled";
const response = (r) => outcomes[r.outcome]?.name ?? "Unknown";
const cl = (t) => new Date(t).toISOString().slice(11, 19);

export function createMap(extensions = {}, storage) {
  const instance = ++mapId;
  let S, w, h, L, ev, bins, pos, areas, points, deep, diveMarks;
  const layoutCache = new Map();
  let savedFingerprint, layoutState;
  const classify = grammar(extensions.families);
  const key = (r, lens = S.lens) => groupKey(r, lens, classify);
  const matches = (r, f) => !f || key(r, f.lens) === f.key;
  const tint = (r) =>
    denied(r)
      ? tone("waiting")
      : cancelled(r)
        ? muted
        : fail(r)
          ? red
          : classify(r).tone
            ? tone(classify(r).tone)
            : null;
  const pigment = (r) => tint(r) || tone(familyTone(r, classify));
  const screen = ([x, y]) => [
    (x - w * S.cx) * S.z + w / 2,
    (y - h * S.cy) * S.z + h / 2,
  ];
  const angleOf = (t) => tau * ((t - L - S.from) / S.span - 0.25);
  function exchange(r, x, y, sz, active = true) {
    let c = tint(r) || sky;
    let rule = outcomes[r.outcome] || outcomes.unknown;
    let tail =
      rule.glyph === "dot"
        ? circle(-3, 0, 2, c)
        : rule.glyph === "stop"
          ? '<path d="M0 -7V7M-9 -4Q-3 -4 -3 0T-9 4" stroke-width="2.8"/>'
          : rule.glyph === "break"
            ? '<path d="M-6 -4L-2 0L-6 4M2 -4L-2 0L2 4" stroke-width="2.5"/>'
            : rule.glyph === "slash"
              ? '<path d="M-6 5L1 -5"/>'
              : '<path d="M-8 -4Q2 -4 2 0T-8 4" stroke-width="2.6"/>' +
                circle(-3, 0, 1.4, c);
    return (
      '<g transform="translate(' +
      x +
      " " +
      y +
      ") scale(" +
      sz / 6 +
      ')" stroke="' +
      c +
      '" stroke-linecap="round" fill="none" opacity="' +
      (active ? 1 : 0.22) +
      '"><g><path d="M-10 -4Q-17 0 -10 4" stroke-width="2.6" opacity=".6"/>' +
      tail +
      "</g></g>"
    );
  }
  function outline(b, x, y, R, c) {
    if (b.a.length < 12 || R < 26) return "";
    let h = Array(12).fill(0);
    for (let r of b.a)
      h[limit(Math.floor(((r.at - L - S.from) * 12) / S.span), 0, 11)]++;
    let a = Array.from({ length: 97 }, (_, i) => {
      let j = Math.floor(i / 8) % 12,
        t = (1 - Math.cos((Math.PI * (i % 8)) / 8)) / 2;
      return polar(
        x,
        y,
        R *
          (0.94 +
            0.18 *
              Math.sqrt(
                ((1 - t) * h[j] + t * h[(j + 1) % 12]) / Math.max(...h),
              )),
        tau * (i / 96 - 0.25),
      );
    });
    return (
      '<path d="M' +
      a.join("L") +
      'Z" fill="' +
      c +
      '" fill-opacity=".045" stroke="' +
      c +
      '" stroke-opacity=".44"/>'
    );
  }
  const territoryId = (provisional = !!S.provisional) =>
    JSON.stringify([
      w,
      h,
      S.lens,
      S.layoutKey,
      provisional,
      S.from,
      S.span,
    ]);

  // Only coordinates and ordinal geometry reach storage. The current scoped
  // facts provide every label and event identifier when restoring a checkpoint.
  const fingerprint = () =>
    hash(JSON.stringify([territoryId(false), ev.map((r) => [r.id, key(r)])]));

  function restoreCheckpoint(scale) {
    if (!S.remember || !storage) return;
    try {
      const raw = storage.getItem(checkpointKey);
      if (!raw) return;
      const saved = JSON.parse(raw);
      if (
        saved.fingerprint !== fingerprint() ||
        !Number.isFinite(saved.start) || saved.start > L || L - saved.start >= S.span ||
        !Array.isArray(saved.roots) || saved.roots.length !== bins.length ||
        new Set(saved.roots.map((root) => root[0])).size !== bins.length
      ) return;
      const roots = saved.roots.map(([i, x, y, offset, arms, slots, phases]) => {
        const bin = bins[i], n = bin?.a.length;
        const ordinals = (values) => Array.isArray(values) && values.length === n &&
          values.every((v) => Number.isSafeInteger(v) && v >= 0);
        if (
          !Number.isInteger(i) || !bin || !Number.isFinite(x) || x < 16 || x > w - 16 ||
          !Number.isFinite(y) || y < 33 || y > h - 34 ||
          !Number.isSafeInteger(offset) || offset < 0 ||
          (arms !== null && (!Number.isSafeInteger(arms) || arms < 1)) ||
          !ordinals(slots) || slots.some((slot) => slot >= checkpointSlotLimit) || !ordinals(phases)
        ) throw new Error("Invalid Atlas geometry");
        const ids = bin.a.map((r) => r.id);
        return {
          k: bin.k, x, y, offset, arms: arms ?? undefined, ids, first: ids[0],
          n, r: scale * (8 + Math.sqrt(n) * 7.8),
          slots: new Map(ids.map((id, j) => [id, slots[j]])),
          phases: new Map(ids.map((id, j) => [id, phases[j]])),
        };
      });
      return {
        start: L, ids: ev.map((r) => r.id), n: ev.length, roots,
        lookup: new Map(roots.map((root) => [root.k, root])),
      };
    } catch {
      // Stale, blocked or malformed tab storage falls back to normal packing.
    }
  }

  function saveCheckpoint(state) {
    if (!S.remember || S.provisional || !storage) return;
    const signature = fingerprint();
    if (signature === savedFingerprint) return;
    const indexes = new Map(bins.map((bin, i) => [bin.k, i]));
    try {
      storage.setItem(checkpointKey, JSON.stringify({
        fingerprint: signature,
        start: L,
        roots: state.roots.map((root) => [
          indexes.get(root.k), root.x, root.y, root.offset || 0, root.arms ?? null,
          root.ids.map((id) => root.slots.get(id)), root.ids.map((id) => root.phases.get(id)),
        ]),
      }));
      savedFingerprint = signature;
    } catch {
      // A browser may disable or exhaust tab storage.
    }
  }

  function territory(w, h) {
    const scale = Math.min(1.3, Math.sqrt((w * h) / 550000)),
      left = 16,
      right = w - 16,
      top = 33,
      bottom = h - 34;
    const territoryKey = territoryId();
    let state = layoutCache.get(territoryKey);
    if (state && L < state.start) {
      state = undefined;
      layoutCache.delete(territoryKey);
    }
    if (
      state &&
      (state.start !== L || state.ids.some((id, i) => id !== ev[i]?.id))
    ) {
      state.roots = state.roots.filter((z) => bins.some((b) => b.k === z.k));
      state.lookup = new Map(state.roots.map((z) => [z.k, z]));
      for (let z of state.roots) {
        z.n = 0;
        z.r = 0;
      }
      state.n = 0;
    }
    if (!state) {
      state = restoreCheckpoint(scale) ?? { n: 0, roots: [], lookup: new Map() };
      if (layoutCache.size > 12) layoutCache.clear();
      layoutCache.set(territoryKey, state);
    }
    state.start = L;
    let roots = state.roots;
    for (let i = state.n; i < ev.length; i++) {
      let k = key(ev[i]),
        z = state.lookup.get(k);
      if (!z) {
        let best = -Infinity;
        for (let j = 0; j < 90; j++) {
          let x =
              left +
              (right - left) * (0.1 + 0.8 * ((hash(k) + j * 0.618033989) % 1)),
            y = top + (bottom - top) * (0.1 + 0.8 * van(j + 1));
          let score = Math.min(x - left, right - x, y - top, bottom - y) * 1.8;
          for (let q of roots)
            score = Math.min(score, Math.hypot(q.x - x, q.y - y) - q.r);
          if (score > best) {
            z = { k, x, y, n: 0, r: 0 };
            best = score;
          }
        }
        roots.push(z);
        state.lookup.set(k, z);
      }
      z.n++;
      z.r = scale * (8 + Math.sqrt(z.n) * 7.8);
      // Only displace neighbours touched by actual growth.
      for (let p = 0; p < 3; p++) {
        for (let a = 0; a < roots.length; a++) {
          let u = roots[a];
          for (let j = 0; j < a; j++) {
            let v = roots[j],
              dx = u.x - v.x,
              dy = u.y - v.y,
              dist = Math.hypot(dx, dy) || 0.001,
              d = u.r + v.r + 8 * scale - dist;
            if (d <= 0) continue;
            let shift = (0.6 * d) / dist,
              portion = v.r / (u.r + v.r);
            u.x += dx * shift * portion;
            u.y += dy * shift * portion;
            v.x -= dx * shift * (1 - portion);
            v.y -= dy * shift * (1 - portion);
          }
          u.x = limit(u.x, left + u.r, right - u.r);
          u.y = limit(u.y, top + u.r, bottom - u.r);
        }
      }
    }
    state.n = ev.length;
    state.ids = ev.map((r) => r.id);
    for (let b of bins) {
      let z = state.lookup.get(b.k);
      // Keep the angle of each surviving seed as the window advances.
      if (z.first !== undefined && z.first !== b.a[0].id) {
        let count = z.ids.indexOf(b.a[0].id);
        z.offset = count < 0 ? 0 : (z.offset || 0) + count;
      }
      z.first = b.a[0].id;
      z.ids = b.a.map((r) => r.id);
      let keep = new Set(z.ids);
      z.slots ??= new Map();
      for (let k of z.slots.keys()) if (!keep.has(k)) z.slots.delete(k);
      let busy = new Set(z.slots.values()),
        next = 0;
      for (let k of z.ids)
        if (!z.slots.has(k)) {
          while (busy.has(next)) next++;
          z.slots.set(k, next++);
        }
      z.phases ??= new Map();
      for (let id of z.phases.keys()) if (!keep.has(id)) z.phases.delete(id);
      for (let [i, id] of z.ids.entries())
        if (!z.phases.has(id)) z.phases.set(id, i + (z.offset || 0));
      Object.assign(b, z);
    }
    return state;
  }
  function packDay() {
    const width = Math.max(1, w - 28), height = Math.max(1, h - 45);
    const weights = bins.map(b => 1.7 + Math.pow(b.a.length, .29));
    const scale = Math.sqrt(width * height * .465 / (Math.PI * weights.reduce((sum, value) => sum + value ** 2, 0)));
    let packed = [];
    function partition(first, last, x, y, width, height) {
      if (last === first + 1) {
        packed[first] = { x: x + width / 2, y: y + height / 2, r: Math.max(1, .43 * Math.min(width, height)) };
        return;
      }
      const total = weights.slice(first, last).reduce((sum, weight) => sum + weight ** 2, 0);
      let middle = first + 1, left = weights[first] ** 2;
      while (middle < last - 1 && left + weights[middle] ** 2 / 2 < total / 2) left += weights[middle++] ** 2;
      const fraction = left / total;
      if (width > height) {
        partition(first, middle, x, y, width * fraction, height);
        partition(middle, last, x + width * fraction, y, width * (1 - fraction), height);
      } else {
        partition(first, middle, x, y, width, height * fraction);
        partition(middle, last, x, y + height * fraction, width, height * (1 - fraction));
      }
    }
    if (bins.length <= 60) {
      for (let factor = 1; factor > .1; factor *= .956) {
        packed = [];
        for (const [index, weight] of weights.entries()) {
          const r = Math.min(.435 * Math.min(width, height), weight * scale) * factor;
          let point, best = -Infinity;
          for (let sample = 0; sample < 530; sample++) {
            const x = 14 + r + ((.31 + .618033989 * sample) % 1) * (width - 2 * r);
            const y = 30 + r + van(sample + 1) * (height - 2 * r);
            let gap = Math.min(x - r - 14, w - 14 - x - r, y - r - 30, h - 15 - y - r);
            for (const q of packed) {
              gap = Math.min(gap, Math.hypot(x - q.x, y - q.y) - r - q.r - 10);
              if (gap < 0) break;
            }
            if (gap < 0) continue;
            const score = index ? gap - .08 * Math.hypot(x - w * .5, y - h * .5)
              : -Math.hypot(x - w * .34, y - h * .52);
            if (score <= best) continue;
            best = score;
            point = { x, y, r };
          }
          if (!point) break;
          packed.push(point);
        }
        if (packed.length === bins.length) break;
      }
    }
    if (packed.length !== bins.length) partition(0, bins.length, 14, 30, width, height);
    for (const [index, b] of bins.entries()) {
      const slots = new Map(b.a.map((r, i) => [r.id, i]));
      Object.assign(b, packed[index], { slots, phases: slots });
    }
  }
  function layout() {
    pos = new Map();
    areas = [];
    if (!ev.length) return;
    const dense = ev.length > 100 || bins.length > 10;
    const state = dense ? (packDay(), null) : territory(w, h);
    for (const b of bins) {
      areas.push(b);
      grow(b, b.r);
    }
    if (state) saveCheckpoint(state);
  }

  const rules = [
    ...(extensions.rules ?? []),
    {
      when: (r, lens) => lens === "runs",
      shape: (r) =>
        r.run
          ? (r.fact.formation ?? "seed")
          : r.layer === "Coordinator"
            ? "hive"
            : "branch",
    },
    {
      when: (r, lens) => lens === "events",
      shape: (r) => ({
        run: "fern", call: "seed", task: "seed", conversation: "hive",
        question: "fern", delivery: "fern", problem: "fern",
      })[r.kind] ?? "branch",
    },
    {
      when: (r, lens) =>
        lens === "host" || lens === "task" || (lens === "work" && !!r.task),
      shape: () => "clock",
    },
    { when: () => true, shape: (r) => classify(r).form },
  ];
  const renderers = {
    fern: {
      grow(b, R) {
        let a = b.a,
          n = a.length,
          phi = hash(b.k) * tau;
        const put = (r, x, y) => pos.set(r.id, [b.x + x, b.y + y]);
        let total = b.a.length,
          arms = b.arms ?? Math.ceil(Math.sqrt(total * 0.52)),
          m = (b.perArm = Math.ceil(total / arms));
        let record = layoutCache.get(territoryId())?.lookup.get(b.k);
        if (record) record.arms = arms;
        b.twigs = [];
        for (let j = 0; j < arms && j * m < total; j++) {
          let line = a.slice(j * m, (j + 1) * m),
            start = phi + (j * tau) / arms;
          b.twigs.push({ line, start });
          line.forEach((r, i) => {
            let f = (i + 0.45) / m,
              ang =
                start + f * 0.95 + (i % 2 === 0 ? 1 : -1) * (0.15 + 0.1 * f);
            let d = R * (0.34 + 0.65 * f);
            put(r, d * Math.cos(ang), d * Math.sin(ang));
          });
        }
      },
      draw(b, x, y, R, c) {
        let p = b.a.map((r) => points.get(r.id)),
          s = "";

        for (let { line, start } of b.twigs) {
          let stem = polar(x, y, R * 0.29, start);
          for (let [i, r] of line.entries()) {
            let q = points.get(r.id),
              f = (i + 0.45) / b.perArm;
            let rad = R * (0.34 + 0.65 * f),
              u = polar(x, y, rad, start + f * 0.95);
            s +=
              poly([stem, u], tone("call"), 1.5, 0.66) +
              curve(stem, q, u, u, tintOf(r), 0.76, 1.1);
            stem = u;
          }
        }
        return s;
      },
    },
    hive: {
      grow(b, R) {
        let a = b.a,
          n = a.length,
          phi = hash(b.k) * tau;
        const put = (r, x, y) => pos.set(r.id, [b.x + x, b.y + y]);

        a = [...a].sort((r, s) => b.slots.get(r.id) - b.slots.get(s.id));
        let maxSlot = Math.max(...b.slots.values()) + 1;
        let step = R / (Math.ceil((Math.sqrt(12 * maxSlot - 3) - 3) / 6) + 0.7);
        let slots = new Map(a.map((r) => [b.slots.get(r.id), r]));
        n = maxSlot;
        b.step = step;
        if (slots.has(0)) put(slots.get(0), 0, 0);
        for (let j = 1, l = 1; j < n; l++) {
          let x = l,
            y = 0;
          for (let d = 0; d < 6; d++)
            for (let i = 0; i < l && j < n; i++) {
              if (slots.has(j)) put(slots.get(j), x * step, y * step);
              j++;
              x += Math.cos(((d + 2) * tau) / 6);
              y += Math.sin(((d + 2) * tau) / 6);
            }
        }
      },
      draw(b, x, y, R, c) {
        let p = b.a.map((r) => points.get(r.id)),
          s = "";

        let size = Math.min(R * 0.5, ((b.step * R) / b.r) * 0.54);
        p.forEach(([u, v], i) => {
          let t = tintOf(b.a[i]);
          s +=
            '<path d="M' +
            Array.from({ length: 6 }, (_, j) =>
              polar(u, v, size, ((j + 0.5) * tau) / 6),
            ).join("L") +
            'Z" fill="' +
            t +
            '" fill-opacity=".09" stroke="' +
            t +
            '" stroke-opacity=".55"/>';
        });
        return s;
      },
    },
    branch: {
      grow(b, R) {
        let a = b.a,
          n = a.length,
          phi = hash(b.k) * tau;
        const put = (r, x, y) => pos.set(r.id, [b.x + x, b.y + y]);

        let families = Object.values(
          Object.groupBy(a, (r) => r.actor || r.verb),
        );
        b.trunks = new Map();
        for (let line of families) {
          let width = (tau * line.length) / n,
            angle = phi + width * 0.5;
          line.forEach((r, i) => {
            let f = (i + 0.7) / line.length,
              rad = R * Math.sqrt(f) * 0.94;
            let theta =
              angle +
              0.82 * f +
              Math.min(width * 0.36, 1.44) *
                (van(b.slots.get(r.id)) - 0.5) *
                1.8;
            b.trunks.set(r.id, angle + 0.82 * f);
            put(r, rad * Math.cos(theta), rad * Math.sin(theta));
          });
          phi += width;
        }
      },
      draw(b, x, y, R, c) {
        let p = b.a.map((r) => points.get(r.id)),
          s = "";

        for (let line of Object.values(
          Object.groupBy(b.a, (r) => r.actor || r.verb),
        )) {
          let trunk = [x, y];
          line.forEach((r, i) => {
            let q = points.get(r.id),
              a = Math.atan2(q[1] - y, q[0] - x),
              d = Math.hypot(q[1] - y, q[0] - x);
            let theta = b.trunks.get(r.id);
            let end = polar(x, y, d * 0.88, theta);
            s +=
              curve(
                trunk,
                end,
                trunk,
                polar(x, y, d * 0.75, theta - 0.08),
                c,
                0.55,
                1.45,
              ) +
              curve(end, q, end, polar(x, y, d * 0.8, a), tintOf(r), 0.64, 1);
            trunk = end;
          });
        }
        return s;
      },
    },
    seed: {
      grow(b, R) {
        let a = b.a,
          n = a.length,
          phi = hash(b.k) * tau;
        const put = (r, x, y) => pos.set(r.id, [b.x + x, b.y + y]);
        a.forEach((r, i) => {
          let f = (i + 0.5) / n,
            d =
              R *
              Math.sqrt(S.lens === "runs" || (S.lens === "events" && (b.a[0].kind === "run" || b.a[0].kind === "call")) ? 0.12 + 0.77 * f : 0.012 + 0.88 * f),
            ang = phi + b.phases.get(r.id) * 2.399963;
          put(r, Math.cos(ang) * d, Math.sin(ang) * d);
        });
      },
      draw(b, x, y, R, c) {
        let p = b.a.map((r) => points.get(r.id)),
          s = "";

        // In the day view the marks themselves trace the spiral at high density.
        if (S.lens === "events" && p.length > 1000 && !deep) return "";
        let stride = p.length > 55 ? 13 : p.length > 20 ? 8 : 3;
        p.forEach(([u, v], i) => {
          let r = b.a[i],
            a = Math.atan2(v - y, u - x),
            d = Math.min(R * 0.18, 5 * S.z),
            t = tintOf(r);
          if (S.lens === "runs" && i >= stride + 8)
            s += poly([p[i - stride - 8], [u, v]], t, 0.6, 0.22);
          if (i >= stride)
            s += curve(
              p[i - stride],
              [u, v],
              p[i - stride],
              polar(u, v, d, a - 1),
              t,
              0.39,
              1,
            );
          s += poly([[u, v], polar(u, v, d, a + 0.43)], t, 1.8, 0.56);
        });
        return s;
      },
    },
  };
  Object.assign(renderers, extensions.shapes);
  function form(b) {
    const r = b.a[0];
    return (
      rules.find((rule) => rule.when(r, S.lens))?.shape(r, S.lens) ?? "branch"
    );
  }
  function renderer(b) {
    const name = form(b);
    return Object.hasOwn(renderers, name) ? renderers[name] : renderers.branch;
  }
  function grow(b, R) {
    if (form(b) === "clock") renderers.seed.grow(b, R);
    else renderer(b).grow(b, R, (id, x, y) => pos.set(id, [b.x + x, b.y + y]));
  }
  function garden(b, x, y, R, c, op) {
    let s = circle(x, y, R, "transparent") + outline(b, x, y, R, c);
    if (S.lens === "runs" && b.a[0].run && form(b) !== "hive") {
      let errors = b.a.filter(fail).length;
      s += ring(x, y, R * 0.29, c, 0.38);
      if (errors && R > 36)
        s +=
          diamond(x - 9, y, 3.4) +
          text(x + 4, y, errors, red, Math.min(R * 0.23, 15), 600);
    }
    s += renderer(b).draw(b, x, y, R, c);
    return '<g opacity="' + op + '">' + s + "</g>";
  }
  const tintOf = (r) =>
    S.lens === "runs" &&
    r.layer === "Tools" &&
    !fail(r) &&
    !denied(r) &&
    !cancelled(r)
      ? { Browser: sky, Commands: tone("call"), Images: tone("lab") }[
          channelName(r)
        ] || tone("conversation")
      : tint(r)
        ? tint(r)
        : r.kind === "run"
          ? sky
          : r.kind === "question"
            ? tone("question")
            : r.kind === "task"
              ? tone("task")
              : r.kind === "call"
                ? r.read
                  ? tone("call")
                  : tone("delivery")
                : tone(r.kind);
  function spread() {
    deep = null;
    diveMarks = new Map();
    if (S.lens === "host") return;
    let b =
      S.focus &&
      S.focus.lens === S.lens &&
      areas.find((z) => z.k === S.focus.key);
    if (!b || !S.inside) return;
    let R = Math.min(w * 0.273, h * 0.394),
      X = w / 2,
      Y = h * 0.49;
    if (w < 590) R = Math.min(w * 0.388, h * 0.334);
    deep = { b, R, X, Y };
    let side = [[], []];
    for (let z of areas) if (z !== b) side[z.x < w / 2 ? 0 : 1].push(z);
    for (let j = 0; j < 2; j++) {
      let a = side[j],
        W = Math.max(40, X - R - 28);
      for (let z of a) {
        let [ox, oy] = [z.x, z.y],
          k = Math.min(0.68, (W / (w * 0.5)) * 1.3);
        z.r *= k;
        z.x = (j ? X + R + 15 : 12) + (((ox - (j * w) / 2) * 2) / w) * W;
        z.y = oy;
      }
      for (let iter = 0; iter < 25; iter++)
        for (let z of a) {
          for (let u of a) {
            if (u === z) continue;
            let dx = z.x - u.x,
              dy = z.y - u.y,
              len = Math.hypot(dx, dy) || 0.01,
              d = z.r + u.r + 4 - len;
            if (d > 0) {
              z.x += (dx * d * 0.5) / len;
              z.y += (dy * d * 0.5) / len;
            }
          }
          let l = j ? X + R + 12 : 8;
          z.x = limit(z.x, l + z.r, l + W - z.r);
          z.y = limit(z.y, 24 + z.r, h - 18 - z.r);
        }
      for (let z of a) {
        let original = bins.find((t) => t.k === z.k);
        for (let r of z.a) {
          let [x, y] = pos.get(r.id);
          pos.set(r.id, [
            z.x + ((x - original.x) * z.r) / original.r,
            z.y + ((y - original.y) * z.r) / original.r,
          ]);
        }
      }
    }
    if (S.lens === "runs" || S.span > dayMs / 96) {
      let ratio = R / b.r;
      for (let r of b.a) {
        let [px, py] = pos.get(r.id),
          p = [X + (px - b.x) * ratio, Y + (py - b.y) * ratio];
        pos.set(r.id, p);
        diveMarks.set(r.id, [polar(X, Y, R, angleOf(r.at)), p]);
      }
      b.x = X;
      b.y = Y;
      b.r = R;
      if (b.step) b.step *= ratio;
      return;
    }
    b.x = X;
    b.y = Y;
    b.r = R;
    let used = [];
    for (let r of b.a) {
      let a = angleOf(r.at),
        base =
          r.kind === "run"
            ? 0.86
            : r.kind === "task"
              ? 0.67
              : r.kind === "question"
                ? 0.49
                : 0.78;
      let q = polar(X, Y, R * base, a),
        d = 0;
      while (
        d < 64 &&
        used.some((p) => Math.hypot(q[0] - p[0], q[1] - p[1]) < 11)
      ) {
        d++;
        q = polar(
          X,
          Y,
          R * limit(base + ((d % 7) - 3) * 0.052, 0.42, 0.94),
          a + Math.ceil(d / 7) * 0.065 * (d % 2 ? -1 : 1),
        );
      }
      used.push(q);
      pos.set(r.id, q);
      diveMarks.set(r.id, [polar(X, Y, R * 0.985, a), q]);
    }
  }
  function clockFace(b, x, y, R) {
    let s = "",
      c = b.c,
      isDeep = deep?.b === b;
    const arc = (r, a, z, c, l, o) =>
      poly(
        Array.from(
          { length: Math.max(3, Math.ceil(Math.abs(z - a) * 15)) },
          (_, i) =>
            polar(
              x,
              y,
              r,
              a +
                ((z - a) * i) /
                  (Math.max(3, Math.ceil(Math.abs(z - a) * 15)) - 1),
            ),
        ),
        c,
        l,
        o,
      );
    if (!isDeep) {
      let t = b.a[0].task;
      if (t && b.a.every((r) => r.task === t)) {
        s += ring(x, y, R * 0.61, c, 0.22);
        b.a.forEach((r, i) => {
          let a = tau * (i / b.a.length - 0.25);
          s += arc(
            R * 0.67,
            a,
            a + (tau * 0.81) / b.a.length,
            tintOf(r),
            Math.min(3, R * 0.075),
            0.68,
          );
        });
      } else if (b.a.length > 4) {
        let v = Object.groupBy(b.a, (r) =>
          Math.floor(((r.at - L - S.from) * 12) / S.span),
        );
        for (let [k, a] of Object.entries(v)) {
          let angle = tau * (+k / 12 - 0.25),
            weight = Math.min(1, (a.length * 6) / b.a.length);
          s += arc(
            R * 0.87,
            angle,
            angle + 0.48,
            c,
            1 + weight * 2,
            0.12 + 0.46 * weight,
          );
        }
      }
      return s;
    }
    let last = b.a.at(-1),
      picked = b.a.find((r) => r.id === S.event),
      r = picked || last;
    for (let f of [0.39, 0.49, 0.67, 0.78, 0.86, 0.985])
      s += ring(x, y, R * f, muted, 0.25);
    for (let i = 0; i < 60; i++) {
      let a = tau * (i / 60 - 0.25);
      s += poly(
        [polar(x, y, R * 1.01, a), polar(x, y, R * (i % 5 ? 1.022 : 1.048), a)],
        muted,
        1,
        0.62,
      );
    }
    for (let i = 0; i < 4; i++) {
      let t = L + S.from + (i * S.span) / 4,
        a = tau * (i / 4 - 0.25);
      let [u, v] = polar(x, y, R * 1.065, a);
      s += text(
        u,
        v + (i === 0 ? -7 : i === 2 ? 7 : 0),
        cl(t).slice(0, S.span < 300000 ? 8 : 5),
        muted,
        11,
        480,
        i === 1 ? "start" : i === 3 ? "end" : "middle",
      );
    }
    let prev;
    for (let r of b.a) {
      let c = tintOf(r),
        q = points.get(r.id),
        tick = screen(diveMarks.get(r.id)[0]),
        a = angleOf(r.at);
      if (r.s != null && r.s < r.at) {
        let start = angleOf(Math.max(L + S.from, r.s));
        s += arc(
          R * (r.kind === "run" ? 0.86 : 0.78),
          start,
          a,
          c,
          r.kind === "run" ? 7 : 2,
          0.82,
        );
      }
      s += poly([tick, q], c, 0.85, 0.45);
      if (
        prev &&
        S.lens !== "runs" &&
        b.a.length <= 70 &&
        ((r.run && r.run === prev.run) || (r.task && r.task === prev.task))
      ) {
        let p = points.get(prev.id);
        s += curve(
          p,
          q,
          [x * 0.37 + p[0] * 0.63, y * 0.37 + p[1] * 0.63],
          [x * 0.37 + q[0] * 0.63, y * 0.37 + q[1] * 0.63],
          c,
          0.28,
          1,
        );
      }
      prev = r;
    }
    s += circle(x, y, R * 0.37, bg, 0.98) + ring(x, y, R * 0.37, c, 0.35);
    let keyname = b.k.length > 16 ? b.k.slice(0, 14) + "…" : b.k;
    let titleSize = Math.min(20, R * 0.14, (R * 1.08) / keyname.length);
    s += text(x, y - 15, keyname, ink, titleSize, 600);
    s += text(
      x,
      y + 5,
      picked ? response(r) : b.a.length + " events",
      muted,
      12,
    );
    if (R > 116)
      s += text(
        x,
        y + 24,
        picked ? cl(r.at) : b.a.filter(fail).length + " failed",
        b.a.some(fail) ? red : muted,
        11,
      );
    return s;
  }

  function drift(p) {
    let z = 1 + (S.z - 1) * 0.28;
    return [
      (p[0] - w * 0.5) * z + w * 0.5 + (w * 0.5 - w * S.cx) * S.z * 0.3,
      (p[1] - h * 0.5) * z + h * 0.5 + (h * 0.5 - h * S.cy) * S.z * 0.3,
    ];
  }
  // A visibility graph over offset obstacle boundaries is used only in tight corridors.
  const laneCache = new Map();
  function walkway(start, finish, obs, gap) {
    let nodes = [start, finish],
      blocks = obs.map(([x, y, r]) => [x, y, r + gap]);
    const blocked = (x, y) =>
      blocks.some(([a, b, r]) => (a - x) ** 2 + (b - y) ** 2 < r * r);
    if (blocked(...finish) || blocked(...start)) return null;
    for (let [x, y, r] of blocks) {
      let d = r / Math.cos(Math.PI / 16) + 1.8;
      for (let j = 0; j < 16; j++) {
        let p = polar(x, y, d, (j * tau) / 16);
        if (
          p[0] > 1 &&
          p[1] > 1 &&
          p[0] < w - 1 &&
          p[1] < h - 1 &&
          !blocked(...p)
        )
          nodes.push(p);
      }
    }
    function clear([x, y], [u, v]) {
      let dx = u - x,
        dy = v - y,
        len = dx * dx + dy * dy || 1;
      for (let i = 0; i < blocks.length; i++) {
        let a = blocks[i],
          t = limit(((a[0] - x) * dx + (a[1] - y) * dy) / len, 0, 1);
        if ((x + t * dx - a[0]) ** 2 + (y + t * dy - a[1]) ** 2 < a[2] ** 2)
          return false;
      }
      return true;
    }
    let n = nodes.length,
      d = new Float64Array(n).fill(Infinity),
      weight = d.slice(),
      seen = new Uint8Array(n),
      prev = new Int32Array(n);
    d[0] = weight[0] = 0;
    while (true) {
      let i = -1,
        best = Infinity;
      for (let j = 0; j < n; j++)
        if (!seen[j] && weight[j] < best) {
          i = j;
          best = weight[j];
        }
      if (i < 0) return null;
      if (i === 1) {
        let route = [];
        while (i) {
          route.unshift(nodes[i]);
          i = prev[i];
        }
        return [start, ...route];
      }
      seen[i] = 1;
      let a = nodes[i];
      for (let j = 1; j < n; j++) {
        if (seen[j]) continue;
        let b = nodes[j],
          cost = d[i] + Math.hypot(a[0] - b[0], a[1] - b[1]) + 1;
        if (cost < d[j] && clear(a, b)) {
          d[j] = cost;
          prev[j] = i;
          weight[j] = cost + Math.hypot(finish[0] - b[0], finish[1] - b[1]);
        }
      }
    }
  }
  function turn(route, rad, shift) {
    let [u, v] = route,
      ang = Math.atan2(v[1] - u[1], v[0] - u[0]);
    let points = [polar(...u, rad * 0.97, ang + shift / Math.max(rad, 1))];
    for (let i = 1; i < route.length - 1; i++) {
      let p = route[i],
        a = route[i - 1],
        b = route[i + 1];
      if (Math.hypot(p[0] - u[0], p[1] - u[1]) < rad * 0.95) continue;
      points.push(
        polar(...p, shift, Math.atan2(b[1] - a[1], b[0] - a[0]) + Math.PI / 2),
      );
    }
    points.push(route.at(-1));
    let pieces = [],
      start = points[0];
    for (let i = 1; i < points.length - 1; i++) {
      let p = points[i],
        a = points[i - 1],
        b = points[i + 1];
      let q = a.map((x, j) => (x + p[j]) / 2),
        r = b.map((x, j) => (x + p[j]) / 2);
      if (i === 1) pieces.push([start, start, q, q]);
      pieces.push([q, p, p, r]);
      start = r;
    }
    return [...pieces, [start, start, points.at(-1), points.at(-1)]];
  }

  function paint() {
    let selected = ev.find((r) => r.id === S.event),
      f = S.focus;
    points = new Map(
      [...pos].map(([id, p]) => [
        id,
        deep && !diveMarks.has(id) ? drift(p) : screen(p),
      ]),
    );
    let base = "",
      dots = "",
      labels = "",
      edges = "",
      top = "";
    const named = new Set();
    const isRelated = (r) => S.operationMembers?.has(r.id);
    let focused = (r) => matches(r, f);
    const path = (d, c, o, z = 1) =>
      '<path fill="none" stroke="' +
      c +
      '" stroke-width="' +
      z +
      '" opacity="' +
      o +
      '" d="' +
      d +
      '"/>';
    for (let b of areas) {
      let far = deep && b !== deep.b,
        [x, y] = (far ? drift : screen)([b.x, b.y]),
        R = b.r * (far ? 1 + (S.z - 1) * 0.28 : S.z),
        count = b.a.filter(focused).length,
        c = count ? b.c : muted,
        n = b.a.length;
      {
        if (b.strip) {
          let t = "No host recorded   " + (S.focus ? count + " / " : "") + n;
          base += path("M12," + (y - 16) + "H" + (w - 12), muted, 0.28);
          labels += group(
            "group:No host recorded",
            t,
            text(20, y, t, muted, 12, 500, "start"),
          );
          continue;
        }
        let op = count ? 1 : deep ? 0.22 : 0.32;
        let disk;
        if ((deep?.b !== b || S.lens === "runs") && form(b) !== "clock")
          disk = garden(b, x, y, R, c, op);
        else {
          disk =
            ring(x, y, R, c, 0.23 * op) +
            ring(x, y, R * 0.9, c, 0.1 * op) +
            circle(x, y, R, c, 0.032 * op);
          disk += '<g opacity="' + op + '">' + clockFace(b, x, y, R) + "</g>";
          for (let r of b.a) {
            let a = tau * ((r.at - L - S.from) / S.span - 0.25);
            disk += path(
              "M" +
                [x + R * 0.97 * Math.cos(a), y + R * 0.97 * Math.sin(a)] +
                "L" +
                [x + R * 1.04 * Math.cos(a), y + R * 1.04 * Math.sin(a)],
              pigment(r),
              op * 0.6,
              1.25,
            );
          }
        }
        if (deep?.b === b && S.lens === "runs") {
          disk += ring(x, y, R * 1.1, muted, 0.23);
          for (let r of b.a) {
            let a = angleOf(r.at),
              picked = r === selected;
            disk += poly(
              [
                polar(x, y, R * 1.08, a),
                polar(x, y, R * (picked ? 1.17 : 1.115), a),
              ],
              tintOf(r),
              picked ? 3 : 1.45,
              fail(r) || denied(r) || picked ? 0.96 : 0.48,
            );
            if (picked)
              disk += poly(
                [points.get(r.id), polar(x, y, R * 1.08, a)],
                tintOf(r),
                1,
                0.47,
              );
          }
          for (let i = 0; i < 4; i++) {
            let [px, py] = polar(x, y, R * 1.14, tau * (i / 4 - 0.25));
            labels += text(
              px,
              py,
              cl(L + S.from + (S.span * i) / 4).slice(0, 5),
              muted,
              11,
              500,
              i === 1 ? "start" : i === 3 ? "end" : "middle",
            );
          }
        }
        const caption = S.lens === "runs" ? runCaption(b.a, b.k, S.suffixes.get(b.a[0].run)) : undefined;
        const dimmed = S.operationMembers && !b.a.some(isRelated);
        const ariaLabel = caption?.failure ? caption.label + " · Failed" : caption?.label ?? b.k;
        const formation = group(deep?.b === b ? "surface" : "group:" + b.k, ariaLabel, disk);
        base += dimmed ? formation.replace("<g ", '<g class="atlas-context" ') : formation;
        if (deep?.b === b) continue;
        if (deep && (S.lens === "runs" || n < 30)) continue;
        const skipsOriginalCaption = !deep && bins.length > 7 && S.lens !== "host" &&
          R < 29 && n < 7 && !b.a.some(fail);
        const usesOriginalCaption = !skipsOriginalCaption && (R > 18 || bins.length <= 6) && y - R > 8;
        if (caption) {
          // Keep the reference task-thread geometry as the caption layer reflows.
          if (usesOriginalCaption) named.add(b.k);
          const { label, priority, quiet, failure } = caption;
          if (priority) {
            const fontSize = 11;
            const pad = Math.min(w / 2, label.length * 3.65 + 5);
            const captionY = y - R - 9 < 11 ? y + R + 10 : y - R - 9;
            labels += '<g aria-hidden="true" pointer-events="none" data-caption="' + priority +
              '" data-below="' + (y + R + 10) + '"' +
              (priority >= 5 ? ' data-near="' + [x, y, R].join(',') + '"' : '') +
              (dimmed ? ' class="atlas-context"' : '') + '>' +
              text(limit(x, pad, w - pad), captionY, label, failure ? red : quiet && n >= 7 ? "var(--atlas-large-caption)" : quiet || !count ? muted : ink,
                fontSize, !quiet && priority >= 6 ? 620 : 530) +
              '</g>';
          }
          continue;
        }
        if (skipsOriginalCaption) continue;
        let name =
          S.lens === "host"
            ? b.k + "   " + (S.focus ? count + " / " : "") + n
            : b.k.length * 6 + 24 > R * 2.3 && bins.length > 6 && n < 16
              ? n
              : b.k + "  " + (S.focus && count < n ? count + "/" : "") + n;
        if (S.lens === "runs" && b.a[0].run)
          name =
            [b.a.find((r) => r.host)?.host, b.k].filter(Boolean).join(" · ") +
            (form(b) === "hive" && b.a.some(fail)
              ? "  ◆ " + b.a.filter(fail).length
              : "");
        if (String(name).length > 24)
          name = String(b.k).slice(0, 15) + "… " + n;
        let padTitle = Math.min(w / 2, String(name).length * 3.4 + 6);
        if (usesOriginalCaption) {
          named.add(b.k);
          labels += group(
            "group:" + b.k,
            b.k,
            text(
              limit(x, padTitle, w - padTitle),
              Math.max(10, y - R - 10),
              name,
              count ? ink : muted,
              11,
              550,
            ),
          );
        }
      }
    }
    if (S.lens === "runs" && !deep) {
      // A shared task is an association, never a transfer or a causal arrow.
      const threads = new Map();
      for (let r of ev)
        if (r.task && r.fact.taskId) {
          if (!threads.has(r.task)) threads.set(r.task, new Map());
          let sets = threads.get(r.task);
          if (!sets.has(key(r))) sets.set(key(r), []);
          sets.get(key(r)).push(r);
        }
      const byGroup = new Map(areas.map(b => [b.k, b]));
      for (let [task, sets] of threads) {
        if (sets.size < 2) continue;
        let nodes = [...sets.keys()].map(k => byGroup.get(k));
        let centers = nodes.map((b) => screen([b.x, b.y]));
        let mid = [0, 1].map(
          (i) => centers.reduce((v, p) => v + p[i], 0) / centers.length,
        );
        if (S.span > dayMs / 96) {
          for (const center of centers) edges += poly([center, mid], tone("task"), .9, .25);
          labels += group("follow:task:" + task, task, ring(...mid, 4, tone("task"), .8));
          continue;
        }
        let center = mid,
          score = Infinity;
        for (let j = -6; j <= 6; j++)
          for (let i = -6; i <= 6; i++) {
            let u = center[0] + i * 16 * S.z,
              v = center[1] + j * 16 * S.z;
            let gap = Math.min(
              ...areas.map((b) => {
                let t = screen([b.x, b.y]);
                return Math.hypot(u - t[0], v - t[1]) - b.r * S.z * 1.11;
              }),
            );
            let cost = Math.hypot(i, j) + Math.max(0, 35 - gap) * 0.55;
            if (cost < score) {
              mid = [u, v];
              score = cost;
            }
          }
        let violet = tone("task");
        for (let [i, b] of nodes.entries()) {
          let u = centers[i],
            a = Math.atan2(mid[1] - u[1], mid[0] - u[0]),
            radius = b.r * S.z;
          let records = sets.get(b.k),
            n = Math.min(5, records.length);
          let obstacles = areas
            .filter((z) => z !== b)
            .map((z) => [
              ...screen([z.x, z.y]),
              z.r * S.z * 1.13 + 7,
              named.has(z.k),
            ]);
          let dist = Math.hypot(u[0] - mid[0], u[1] - mid[1]);
          // Score the rendered cubic, including the starting rim and both outside lanes.
          const lane = (bend, k, width) => {
            let off = bend + (k - (n - 1) / 2) * width,
              ctrl = (t) => [
                u[0] + (mid[0] - u[0]) * t - dist * off * 0.55 * Math.sin(a),
                u[1] + (mid[1] - u[1]) * t + dist * off * 0.55 * Math.cos(a),
              ];
            let near = ctrl(0.33);
            return [
              polar(
                ...u,
                radius * 0.97,
                Math.atan2(near[1] - u[1], near[0] - u[0]),
              ),
              near,
              ctrl(0.67),
              mid,
            ];
          };
          let geometry = [w, h, n, u, radius, mid, obstacles].join(",");
          let route, walk, width;
          let cached = laneCache.get(geometry);
          if (cached) {
            ({ route, walk, width } = cached);
          } else {
            let best = Infinity;
            for (let bend of [
              0, 0.14, -0.14, 0.28, -0.28, 0.43, -0.43, 0.62, -0.62,
            ]) {
              for (let width of [0.043, 0.016]) {
                let cost = Math.abs(bend) * 1.5 + (0.043 - width) * 23;
                if (cost >= best) continue;
                let paths = [];
                for (let k = 0; k < n && cost < best; k++) {
                  let path = lane(bend, k, width);
                  paths.push(path);
                  let [p, l, r, q] = path;
                  for (let h1 = 0; h1 <= 32 && cost < best; h1++) {
                    let t = h1 / 32,
                      o = 1 - t,
                      x =
                        o ** 3 * p[0] +
                        3 * o * o * t * l[0] +
                        3 * o * t * t * r[0] +
                        t ** 3 * q[0],
                      y =
                        o ** 3 * p[1] +
                        3 * o * o * t * l[1] +
                        3 * o * t * t * r[1] +
                        t ** 3 * q[1];
                    for (let [ox, oy, rad] of obstacles) {
                      if (Math.abs(ox - x) > rad || Math.abs(oy - y) > rad)
                        continue;
                      cost += Math.max(0, rad - Math.hypot(ox - x, oy - y));
                    }
                  }
                }
                if (cost < best) {
                  best = cost;
                  route = paths;
                }
              }
              if (!best) break;
            }
            walk = null;
            width = 1.5;
            if (best > 3) {
              let hulls = areas
                .filter((z) => z !== b)
                .map((z) => [...screen([z.x, z.y]), z.r * S.z]);
              for (let gap of [12, 7, 3, 1]) {
                walk = walkway(u, mid, hulls, gap);
                if (walk) {
                  width = Math.min(1.7, gap * 0.18);
                  break;
                }
              }
            }
            if (laneCache.size > 160) laneCache.clear();
            laneCache.set(geometry, { route, walk, width });
          }
          let mask =
            "guard" +
            instance +
            "-" +
            i +
            "x" +
            nodes.length +
            "x" +
            edges.length;
          if (obstacles.length)
            edges +=
              '<defs><mask maskUnits="userSpaceOnUse" x="0" y="0" width="' +
              w +
              '" height="' +
              h +
              '" id="' +
              mask +
              '"><rect width="100%" height="100%" fill="white"/>' +
              obstacles
                .map(
                  // Only a drawn caption hides the thread behind it.
                  ([ox, oy, rad, caption]) =>
                    circle(ox, oy, ((rad - 7) / 1.13) * 1.07 + 1, "black") +
                    (caption
                      ? '<rect x="' +
                        (ox - 65) +
                        '" y="' +
                        (oy - (rad - 7) / 1.13 - 18) +
                        '" width="130" height="16" fill="black"/>'
                      : ""),
                )
                .join("") +
              '</mask></defs><g mask="url(#' +
              mask +
              ')">';
          for (let j = 0; j < n; j++) {
            let r = records[Math.floor(((j + 0.5) * records.length) / n)],
              segments = walk
                ? turn(walk, radius, (j - (n - 1) / 2) * width)
                : route?.[j]
                  ? [route[j]]
                  : [];
            for (let [p, near, far, end] of segments)
              edges += curve(
                p,
                end,
                near,
                far,
                violet,
                f && focused(r) ? 0.75 : f ? 0.09 : 0.46,
                0.95,
              );
          }
          if (obstacles.length) edges += "</g>";
        }
        labels += group(
          "follow:task:" + task,
          task,
          circle(mid[0], mid[1] - 7, 15, "transparent") +
            ring(...mid, 4, violet, 0.9) +
            circle(...mid, 2, violet, 0.95) +
            text(mid[0], mid[1] - 13, task, violet, 12, 600),
        );
      }
    }
    if (S.lens === "streams") {
      let parents = new Map(
        ev
          .filter((r) => r.trace && r.span)
          .map((r) => [r.trace + ":" + r.span, r]),
      );
      for (let r of ev) {
        let a = parents.get(r.trace + ":" + r.parent);
        if (
          !a ||
          a.trace !== r.trace ||
          (selected && selected !== a && selected !== r)
        )
          continue;
        let p = points.get(a.id),
          q = points.get(r.id);
        edges += curve(
          p,
          q,
          [p[0], q[1]],
          [q[0], p[1]],
          tintOf(r),
          selected ? 0.85 : 0.22,
          1,
        );
      }
    }
    const singletonFailures = new Set(bins.flatMap(({ a }) =>
      S.lens === "runs" && a.length === 1 && a[0].run && fail(a[0]) ? [a[0].id] : [],
    ));
    const dotSizes = new Map(areas.map(b => [
      b.k, Math.max(.55, Math.min(2.45, b.r * 1.4 / Math.sqrt(b.a.length))),
    ]));
    let colony = "", cores = "", failureFrames = "";
    const quiet = new Map();
    const quietOverview = ev.length > 100;
    function quietDot(x, y, r, color, sharp) {
      let path = quiet.get(color);
      if (!path) quiet.set(color, path = []);
      const px = num(x), py = num(y), radius = num(r);
      path.push(sharp ? `M${px} ${num(y - r)}l${radius} ${radius} -${radius} ${radius} -${radius} -${radius}Z`
        : `M${num(x - r)} ${py}a${radius} ${radius} 0 1 0 ${num(2 * r)} 0a${radius} ${radius} 0 1 0 -${num(2 * r)} 0Z`);
    }
    for (let r of ev) {
      let [x, y] = points.get(r.id);
      if (S.highlight?.has(r.id)) {
        const teal = "var(--atlas-colony-teal)";
        const ice = "var(--atlas-colony-ice)";
        colony += '<g class="atlas-colony-member"><path class="atlas-petal" transform="translate(' + x + ' ' + y +
          ')" d="M0 -15 C5 -15 5 -7 9 -6 C17 -4 17 4 9 6 C5 7 5 15 0 15 C-5 15 -5 7 -9 6 C-17 4 -17 -4 -9 -6 C-5 -7 -5 -15 0 -15Z"/>' +
          ring(x, y, 9.5, teal, 0.95, 'stroke-dasharray="2 2"') +
          ring(x, y, 6.4, ice, 0.98) + "</g>";
        cores += circle(x, y, 3.5, teal, 0.36) + circle(x, y, 1.55, ice);
      }
      if (singletonFailures.has(r.id)) {
        const related = isRelated(r);
        const size = related ? 9.6 : 7.5;
        failureFrames += '<path class="atlas-failure-frame' + (related ? " atlas-failure-member" : "") +
          '" d="M' + x + ' ' + (y - size) + 'l' + size + ' ' + size + ' -' + size + ' ' + size +
          ' -' + size + ' -' + size + 'Z"/>';
      }
      let c = tintOf(r),
        hot = focused(r),
        active = selected === r,
        size = limit((dotSizes.get(key(r)) ?? 2.45) * Math.sqrt(S.z), .55, 6);
      if (S.lens === "host" && !r.host) size = Math.min(1.65, size);
      if (deep) size = diveMarks.has(r.id) ? 4.1 : 1.75;
      if (S.depth === "groups" && !deep && !active) continue;
      if (quietOverview && !active && !isRelated(r)) {
        quietDot(x, y, fail(r) || denied(r) ? size * 1.3 : size * .49, c, fail(r) || denied(r));
        continue;
      }
      let mark =
        r.layer !== "History" || denied(r) || cancelled(r)
          ? denied(r) ||
            active ||
            S.z > 1.6 ||
            (deep && diveMarks.has(r.id) && S.lens !== "runs")
            ? exchange(r, x + 4, y, denied(r) ? 7 : 4.7, hot || denied(r))
            : cancelled(r)
              ? poly(
                  [
                    [x - 2, y + 2],
                    [x + 2, y - 2],
                  ],
                  muted,
                  2,
                  1,
                )
              : fail(r)
                ? diamond(x, y, 4)
                : ring(x, y, size, c, hot ? 0.9 : 0.22) +
                  circle(x, y, size * 0.54, c, hot ? 0.6 : 0.15)
          : fail(r)
            ? diamond(x, y, 5.4)
            : circle(
                x,
                y,
                size,
                c,
                hot ? (S.lens === "host" && !r.host && !f ? 0.55 : 0.94) : 0.14,
              );
      if (active || (hot && f && (!deep || selected)))
        mark += ring(
          x,
          y,
          size + (active ? 6 : 2),
          active ? ink : c,
          active ? 1 : 0.8,
        );
      let s =
        '<g class="spot" data-i="' +
        escaped(r.id) +
        '" data-highlighted="' + (S.highlight?.has(r.id) ? 'true' : 'false') + '"><title>' +
        escaped(
          [r.task, r.actor, r.tool || r.kind, cl(r.at)]
            .filter(Boolean)
            .join(" · "),
        ) +
        "</title>" +
        mark +
        circle(x, y, Math.max(size, 1.2) + 1, "transparent") +
        "</g>";
      if (active || denied(r)) top += s;
      else if (fail(r)) top = s + top;
      else dots += s;
    }
    if (!ev.length) labels += text(w / 2, h / 2, S.empty, muted);
    return svg(
      w,
      h,
      '<g class="canvas-art">' +
        base +
        '<g pointer-events="none">' +
        edges +
        "</g></g>" +
        (colony ? '<g class="atlas-colony" aria-hidden="true" pointer-events="none">' + colony + "</g>" : "") +
        (failureFrames ? '<g aria-hidden="true" pointer-events="none">' + failureFrames + "</g>" : "") +
        '<g class="atlas-quiet-points" aria-hidden="true" pointer-events="none">' +
        [...quiet].map(([color, path]) => '<path fill="' + color + '" d="' + path.join('') + '"/>').join('') +
        "</g>" +
        dots +
        top +
        (cores ? '<g class="atlas-colony-cores" aria-hidden="true" pointer-events="none">' + cores + "</g>" : "") +
        '<g class="canvas-caption">' +
        labels +
        "</g>",
    );
  }

  return {
    paint(state) {
      S = state;
      w = S.width;
      h = S.height;
      L = S.start;
      ev = S.marks;
      const geometry = [ev, w, h, L, S.lens, S.from, S.span, S.focus, S.inside,
        S.layoutKey, S.provisional, S.remember];
      if (!layoutState || geometry.some((value, index) => value !== layoutState[index])) {
        bins = Object.entries(Object.groupBy(ev, (r) => key(r)))
          .map(([k, a]) => ({
            k,
            a,
            c: pigment(a.find((r) => !fail(r)) || a[0]),
          }))
          .sort((a, b) => b.a.length - a.a.length || a.k.localeCompare(b.k));
        layout();
        areas = areas.map((b) => ({ ...b }));
        spread();
        layoutState = geometry;
      }
      return paint();
    },
    key,
    matches,
    tone: (r) => tone(familyTone(r, classify)),
    point(id) {
      return points?.get(id);
    },
    picked(x, y) {
      if (!points || S.depth === "groups" && !deep) return undefined;
      let nearest, distance = 3.5;
      for (const [id, p] of points) {
        const delta = Math.hypot(x - p[0], y - p[1]);
        if (delta >= distance) continue;
        nearest = id;
        distance = delta;
      }
      return nearest;
    },
  };
}
