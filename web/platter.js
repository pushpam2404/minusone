// Draws the files of the database as tracks on a spinning disk. One mark is one
// piece of a file, so what you see is what the simulated disk really holds.

const TAU = Math.PI * 2;
const SLOTS = 108; // marks in one full turn
const INNER = 0.4; // share of the radius taken by the hub
const OUTER = 0.955;
const PIVOT = { distance: 1.2, angle: Math.PI / 4, arm: 1.02 };
const FLASH = 700;
const TURN = 26_000; // ms for one turn at full speed

const still = matchMedia("(prefers-reduced-motion: reduce)");

function palette() {
  const css = getComputedStyle(document.body);
  const read = (name) => css.getPropertyValue(name).trim();
  return {
    synced: read("--mark"), waiting: read("--waiting"), lost: read("--lost"), groove: read("--groove"),
    metal: [read("--metal-1"), read("--metal-2"), read("--metal-3")], arm: read("--arm"), edge: read("--arm-edge"), hub: read("--hub"),
  };
}

// Files get whole rings, from the outside in, in the order the disk lists them.
function layOut(files) {
  let ring = 0;
  return files.map((f) => {
    const first = ring;
    ring += Math.max(1, Math.ceil(f.pieces.length / SLOTS));
    return { ...f, first, rings: ring - first };
  });
}

export function createPlatter(canvas) {
  const ctx = canvas.getContext("2d");
  const marks = document.createElement("canvas");
  const pen = marks.getContext("2d");
  let colours = palette();
  let tracks = [];
  let born = new Map(); // "file:index" -> when it was written
  let size = 0;
  let turned = 0;
  let speed = 0;
  let powered = false;
  let headAt = INNER;
  let headTo = INNER;
  let picked = null;
  let stale = true;
  let visible = true;
  let queued = false;
  let last = 0;

  const pitch = () => {
    const rings = tracks.reduce((n, t) => n + t.rings, 0);
    return Math.min(0.07, (OUTER - INNER - 0.03) / Math.max(1, rings));
  };
  const ringAt = (ring) => OUTER - (ring + 0.5) * pitch();

  function drawMarks(now) {
    const r = size / 2;
    pen.setTransform(1, 0, 0, 1, 0, 0);
    pen.clearRect(0, 0, size, size);
    pen.translate(r, r);
    const step = TAU / SLOTS;
    const wide = pitch() * r * 0.62;
    let busy = false;
    for (const t of tracks) {
      pen.globalAlpha = picked && picked !== t.name ? 0.22 : 1;
      [...t.pieces].forEach((state, i) => {
        const at = ringAt(t.first + Math.floor(i / SLOTS)) * r;
        const from = (i % SLOTS) * step + t.first * 0.9;
        const age = now - (born.get(`${t.name}:${i}`) ?? -FLASH);
        const fresh = powered && age < FLASH;
        busy ||= fresh;
        pen.beginPath();
        if (state === "z") {
          pen.arc(0, 0, at + wide / 2, from, from + step * 0.72);
          pen.arc(0, 0, at - wide / 2, from + step * 0.72, from, true);
          pen.closePath();
          pen.lineWidth = Math.max(1, r * 0.005);
          pen.strokeStyle = colours.lost;
        } else {
          pen.arc(0, 0, at, from, from + step * 0.72);
          pen.lineWidth = wide;
          pen.strokeStyle = state === "u" || fresh ? colours.waiting : colours.synced;
        }
        pen.stroke();
      });
    }
    pen.globalAlpha = 1;
    stale = busy;
  }

  function drawMetal(r) {
    const [dark, mid, light] = colours.metal;
    const sheen = ctx.createConicGradient(-0.6, r, r);
    [[0, mid], [0.09, light], [0.2, mid], [0.33, dark], [0.46, mid], [0.57, light], [0.68, mid], [0.84, dark], [1, mid]]
      .forEach(([at, colour]) => sheen.addColorStop(at, colour));
    ctx.fillStyle = sheen;
    ctx.beginPath();
    ctx.arc(r, r, r * 0.985, 0, TAU);
    ctx.fill();
    ctx.strokeStyle = colours.groove;
    ctx.lineWidth = Math.max(1, r * 0.002);
    for (let g = INNER; g <= 0.986; g += 0.0863) {
      ctx.beginPath();
      ctx.arc(r, r, g * r, 0, TAU);
      ctx.stroke();
    }
  }

  // The ring that holds the platter down. Its screws turn with it.
  function drawClamp(r) {
    ctx.fillStyle = colours.hub;
    ctx.strokeStyle = colours.edge;
    ctx.lineWidth = Math.max(1, r * 0.002);
    ctx.beginPath();
    ctx.arc(0, 0, r * 0.365, 0, TAU);
    ctx.fill();
    ctx.stroke();
    for (let i = 0; i < 6; i++) {
      const at = (i / 6) * TAU;
      ctx.beginPath();
      ctx.arc(Math.cos(at) * r * 0.322, Math.sin(at) * r * 0.322, r * 0.017, 0, TAU);
      ctx.fillStyle = colours.arm;
      ctx.fill();
    }
  }

  // The arm turns around a fixed pivot, so its angle follows from how far out
  // the track is (law of cosines).
  function drawArm(r) {
    const { distance: d, angle, arm } = PIVOT;
    const px = r + Math.cos(angle) * d * r;
    const py = r + Math.sin(angle) * d * r;
    const bend = Math.acos((d * d + arm * arm - headAt * headAt) / (2 * d * arm));
    ctx.save();
    ctx.translate(px, py);
    ctx.rotate(angle + Math.PI + bend);
    ctx.shadowColor = "rgb(0 0 0 / .32)";
    ctx.shadowBlur = r * 0.016;
    ctx.shadowOffsetY = r * 0.008;
    const reach = arm * r;
    const line = (points) => points.forEach(([x, y], i) => ctx[i ? "lineTo" : "moveTo"](x * reach, y * reach));
    ctx.fillStyle = colours.arm;
    ctx.beginPath();
    line([[0, -0.12], [0.56, -0.034], [0.66, -0.016], [0.95, -0.008], [0.95, 0.008], [0.66, 0.016], [0.56, 0.034], [0, 0.12]]);
    ctx.arc(0, 0, 0.12 * reach, Math.PI / 2, -Math.PI / 2);
    ctx.closePath();
    line([[0.19, -0.056], [0.19, 0.056], [0.47, 0.018], [0.47, -0.018]]);
    ctx.closePath();
    ctx.fill("evenodd");
    ctx.beginPath();
    ctx.roundRect(0.94 * reach, -0.02 * reach, 0.05 * reach, 0.04 * reach, 0.005 * reach);
    ctx.fill();
    ctx.shadowColor = "transparent";
    ctx.strokeStyle = colours.edge;
    ctx.lineWidth = Math.max(1, r * 0.004);
    for (const ring of [0.075, 0.03]) {
      ctx.beginPath();
      ctx.arc(0, 0, ring * reach, 0, TAU);
      ctx.stroke();
    }
    ctx.restore();
  }

  function frame(now) {
    queued = false;
    const dt = Math.min(50, now - last);
    last = now;
    const calm = still.matches;
    speed += ((powered && !calm ? 1 : 0) - speed) * Math.min(1, dt / (powered ? 700 : 420));
    turned = (turned + (dt / TURN) * TAU * speed) % TAU;
    headAt += (headTo - headAt) * (calm ? 1 : Math.min(1, dt / 90));
    if (stale) drawMarks(now);
    const r = size / 2;
    ctx.clearRect(0, 0, size, size);
    drawMetal(r);
    ctx.save();
    ctx.translate(r, r);
    ctx.rotate(turned);
    ctx.drawImage(marks, -r, -r);
    drawClamp(r);
    ctx.restore();
    drawArm(r);
    if (stale || speed > 0.002 || Math.abs(headTo - headAt) > 0.0005) wake();
  }

  function wake() {
    if (queued || !visible || !size) return;
    queued = true;
    requestAnimationFrame(frame);
  }

  function repaint() {
    stale = true;
    wake();
  }

  new ResizeObserver(([entry]) => {
    size = Math.round(entry.contentRect.width * Math.min(2, devicePixelRatio));
    canvas.width = canvas.height = marks.width = marks.height = size;
    repaint();
  }).observe(canvas);
  new IntersectionObserver(([entry]) => {
    visible = entry.isIntersecting;
    wake();
  }).observe(canvas);

  return {
    // files: [{name, pieces}]. The arm goes to the last file that changed.
    show(files) {
      const before = new Map(tracks.map((t) => [t.name, t.pieces]));
      const now = performance.now();
      const seen = new Map();
      tracks = layOut(files);
      for (const t of tracks) {
        const old = before.get(t.name);
        [...t.pieces].forEach((state, i) => {
          const key = `${t.name}:${i}`;
          seen.set(key, before.size && old?.[i] !== state ? now : born.get(key) ?? -FLASH);
        });
        if (old !== t.pieces && powered) headTo = ringAt(t.first + t.rings - 1);
      }
      born = seen;
      repaint();
    },
    power(on) {
      powered = on;
      if (!on) headTo = INNER + 0.02;
      colours = palette();
      repaint();
    },
    pick(name) {
      picked = name;
      repaint();
    },
  };
}
