// Connects a sandbox without a network to yaaf's proxies, over unix sockets.
//   relay               beside the sandboxes: from the sockets to the proxies. It reads
//                       "port host" lines, and prints the port when its socket is there
//   sandbox 8091 8092   inside of one: from 127.0.0.1 to the sockets
const net = require("node:net");
const fs = require("node:fs");
const [mode, ...ports] = process.argv.slice(1);

function listen(where, to, ready) {
  const server = net.createServer({ allowHalfOpen: true }, (from) => {
    const up = net.connect({ allowHalfOpen: true, ...to });
    const end = () => {
      from.destroy();
      up.destroy();
    };
    from.on("error", end);
    up.on("error", end);
    from.pipe(up);
    up.pipe(from);
  });
  server.on("error", (err) => {
    console.error(`yaaf: ${err.message}`);
    process.exit(1);
  });
  server.listen(where, ready);
}

const socket = (port) => `/run/yaaf-relay/${port}.sock`;
if (mode === "sandbox") {
  let left = ports.length;
  for (const port of ports) {
    listen({ host: "127.0.0.1", port: Number(port) }, { path: socket(port) }, () => {
      if (--left === 0) fs.writeFileSync("/tmp/.yaaf-relay", "");
    });
  }
} else {
  const lines = require("node:readline").createInterface({ input: process.stdin });
  lines.on("line", (line) => {
    const [port, host] = line.split(" ");
    listen({ path: socket(port) }, { host, port: Number(port) }, () => {
      fs.chmodSync(socket(port), 0o666);
      console.log(port);
    });
  });
  lines.on("close", () => process.exit(0));
}
