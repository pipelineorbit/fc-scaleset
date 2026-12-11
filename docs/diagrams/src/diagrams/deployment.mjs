export const meta = {
  width: 1280,
  height: 760,
  title: 'Where it runs: all in one, all in one with other servers, or a separate controller',
  description: 'Left: all in one, private. On one server the controller with SQLite and the agent run side by side; the agent connects to the controller on 127.0.0.1 and the web UI is reached over SSH. Middle: all in one, with other servers. The same server also accepts agents from other servers on its public agent port 8443, while its own agent still connects on 127.0.0.1; its jobs run next to the fleet\'s credentials. Right: a separate controller, with its database on a small VM, and servers whose agents connect out to its agent port; the UI is reached through a VPN or proxy. In all three, runners in microVMs talk to GitHub directly.',
};

function server(d, x, y, label, key) {
  d.box({ x, y, w: 128, h: 168, color: 'green', key: `srv${key}` });
  d.text(x + 64, y + 20, label, { size: 16 });
  d.box({ x: x + 14, y: y + 36, w: 100, h: 44, color: 'white', label: 'agent', size: 17, key: `ag${key}` });
  for (let r = 0; r < 2; r++) {
    for (let i = 0; i < 3; i++) d.vm({ x: x + 14 + i * 35, y: y + 94 + r * 32, w: 29, h: 24, label: '', key: `v${key}${r}${i}` });
  }
}

// bus draws the controller's agent port with servers below it dialing in.
function bus(d, px, ctl, label, key) {
  const y = 476;
  d.line([[px + 30, y], [px + 366, y]], { width: 2.2, key: `bus${key}` });
  d.text(px + 198, y - 14, label, { size: 15, fill: '#5c636a' });
  d.arrow({ x: ctl.x + ctl.w - 20, y }, ctl, { toSide: 'bottom', toT: (ctl.w - 20) / ctl.w });
  [px + 40, px + 228].forEach((x, i) => {
    server(d, x, 530, `server ${i + 2}`, `${key}${i}`);
    d.arrow({ x: x + 64, y: 530 }, { x: x + 64, y: y + 3 }, { gap: 0 });
  });
  return { x: px + 356, y: 600 };
}

export default function (d) {
  d.text(40, 36, 'Where it runs', { size: 30, anchor: 'start' });
  d.text(40, 68, 'Same binary, same config files. Only the addresses change.', { size: 17, anchor: 'start', fill: '#5c636a' });

  const w = 396;
  const [p1, p2, p3] = [30, 442, 854];

  // All in one, private.
  d.group({ x: p1, y: 110, w, h: 620, label: 'all in one' });
  const gh1 = d.cloud({ x: p1 + 226, y: 126, w: 150, h: 84, label: 'GitHub', size: 20 });
  d.box({ x: p1 + 18, y: 232, w: 360, h: 330, color: 'green', key: 'single' });
  d.text(p1 + 36, 254, 'server', { size: 18, anchor: 'start' });
  const ctl1 = d.box({ x: p1 + 36, y: 276, w: 150, h: 96, color: 'blue', label: 'controller', sub: 'UI on 127.0.0.1', size: 21 });
  const db1 = d.cylinder({ x: p1 + 44, y: 420, w: 116, h: 86, label: 'SQLite' });
  const ag1 = d.box({ x: p1 + 236, y: 380, w: 126, h: 72, color: 'white', label: 'agent', sub: 'root, KVM', size: 20 });
  for (let i = 0; i < 3; i++) d.vm({ x: p1 + 238 + i * 42, y: 470, w: 36, h: 30, label: '', key: `sv${i}` });
  d.text(p1 + 299, 528, 'microVMs', { size: 15, fill: '#5c636a' });
  d.arrow(ag1, ctl1, { fromSide: 'top', fromT: 0.5, toSide: 'right', toT: 0.5, via: [{ x: p1 + 299, y: 324 }], label: '127.0.0.1:8443', labelAt: 0.66, labelDy: -12 });
  d.arrow(ctl1, db1, { head: 'both', fromSide: 'bottom', fromT: 0.4, toSide: 'top', toT: 0.5 });
  d.arrow(ctl1, gh1, { fromSide: 'top', fromT: 0.5, toSide: 'left', toT: 0.5, via: [{ x: p1 + 111, y: 168 }] });
  d.arrow({ x: p1 + 362, y: 485 }, gh1, { toSide: 'bottom', toT: 0.84, via: [{ x: p1 + 372, y: 485 }, { x: p1 + 372, y: 222 }], dashed: true, color: 'violet', label: 'runners', labelAt: 0.5, labelDx: -30, labelDy: 0 });
  const you1 = d.browser({ x: p1 + 230, y: 610, w: 140, h: 76, label: 'you' });
  d.arrow(you1, ctl1, { fromSide: 'left', fromT: 0.6, toSide: 'bottom', toT: 0.92, via: [{ x: p1 + 172, y: 656 }], label: 'ssh -L 8080', labelAt: 0.35, labelDx: 46, labelDy: 0 });

  // All in one, with other servers.
  d.group({ x: p2, y: 110, w, h: 620, label: 'all in one, with other servers' });
  const gh2 = d.cloud({ x: p2 + 246, y: 126, w: 130, h: 78, label: 'GitHub', size: 20 });
  d.box({ x: p2 + 18, y: 222, w: 360, h: 210, color: 'green', key: 'hybrid' });
  d.text(p2 + 36, 244, 'server 1', { size: 17, anchor: 'start' });
  const ctl2 = d.box({ x: p2 + 36, y: 262, w: 150, h: 84, color: 'blue', label: 'controller', sub: 'fleet credentials', size: 21 });
  d.cylinder({ x: p2 + 44, y: 356, w: 100, h: 64, label: 'SQLite', size: 17 });
  const ag2 = d.box({ x: p2 + 256, y: 262, w: 106, h: 60, color: 'white', label: 'agent', size: 20 });
  for (let i = 0; i < 3; i++) d.vm({ x: p2 + 254 + i * 38, y: 360, w: 32, h: 26, label: '', key: `hv${i}` });
  d.arrow(ag2, ctl2, { fromT: 0.6, toT: 0.4, label: '127.0.0.1', labelDy: -12 });
  d.arrow(ctl2, gh2, { fromSide: 'top', fromT: 0.5, toSide: 'left', toT: 0.5, via: [{ x: p2 + 111, y: 165 }] });
  const r2 = bus(d, p2, ctl2, 'ctl.example.com:8443', 'h');
  d.arrow({ x: r2.x, y: r2.y }, gh2, { toSide: 'bottom', toT: 0.84, via: [{ x: p2 + 384, y: r2.y }, { x: p2 + 384, y: 214 }], dashed: true, color: 'violet', label: 'runners', labelAt: 0.28, labelDx: -30, labelDy: 0 });

  // A separate controller.
  d.group({ x: p3, y: 110, w, h: 620, label: 'a separate controller' });
  const db3 = d.cylinder({ x: p3 + 16, y: 140, w: 96, h: 84, label: 'SQLite', size: 17 });
  const ctl3 = d.box({ x: p3 + 128, y: 140, w: 150, h: 84, color: 'blue', label: 'controller', sub: 'a small VM', size: 21 });
  const gh3 = d.cloud({ x: p3 + 290, y: 136, w: 96, h: 76, label: 'GitHub', size: 18, bumps: 8 });
  d.arrow(ctl3, db3, { head: 'both' });
  d.arrow(ctl3, gh3);
  const you3 = d.browser({ x: p3 + 26, y: 290, w: 120, h: 66, label: 'you' });
  d.arrow(you3, ctl3, { fromSide: 'right', fromT: 0.4, toSide: 'bottom', toT: 0.25, via: [{ x: p3 + 166, y: 316 }] });
  d.text(p3 + 86, 384, 'VPN or proxy', { size: 15, fill: '#5c636a' });
  const r3 = bus(d, p3, ctl3, 'agent port 8443', 'f');
  d.arrow({ x: r3.x, y: r3.y }, gh3, { toSide: 'bottom', toT: 0.7, via: [{ x: p3 + 384, y: r3.y }, { x: p3 + 384, y: 230 }], dashed: true, color: 'violet', label: 'runners', labelAt: 0.28, labelDx: -30, labelDy: 0 });
}
