// SPDX-License-Identifier: Apache-2.0

// A company proxy for test_tools_updater.sh: it needs a password and inspects
// TLS traffic with a certificate of its own private CA. It answers for
// https://vendor.example itself, with the files in a folder.
// Usage: test_proxy.mjs <folder> <TLSv1.2 | TLSv1.3>
// Writes ca.pem, requests.log and then port into the folder's parent.
import { createSign, generateKeyPairSync, randomBytes } from 'node:crypto';
import { appendFileSync, readFileSync, renameSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { createServer as createTLSServer } from 'node:https';
import { dirname, join } from 'node:path';

const [root, version] = process.argv.slice(2);
const out = dirname(root);

// Just enough DER to make certificates: Node.js can only read them.
const der = (tag, ...parts) => {
  const body = Buffer.concat(parts);
  const length = body.length < 128 ? [body.length] : [0x82, body.length >> 8, body.length & 255];
  return Buffer.concat([Buffer.from([tag, ...length]), body]);
};
const seq = (...parts) => der(0x30, ...parts);
const oid = (...bytes) => der(6, Buffer.from(bytes));
const ecdsaSHA256 = seq(oid(0x2a, 0x86, 0x48, 0xce, 0x3d, 4, 3, 2));
const name = (text) => seq(der(0x31, seq(oid(0x55, 4, 3), der(12, Buffer.from(text)))));
const time = (hours) => der(0x17, Buffer.from(new Date(Date.now() + hours * 3600e3).toISOString().replace(/^..|[-:T]|\.\d+/g, '')));
const extension = (id, value) => seq(oid(0x55, 0x1d, id), der(4, value));
const yes = der(1, Buffer.from([255]));
function certificate(subject, publicKey, issuer, issuerKey, ext) {
  const tbs = seq(der(0xa0, der(2, Buffer.from([2]))), der(2, Buffer.from([1]), randomBytes(8)), ecdsaSHA256, name(issuer),
    seq(time(-1), time(1)), name(subject), publicKey.export({ type: 'spki', format: 'der' }), der(0xa3, seq(ext)));
  const signature = createSign('sha256').update(tbs).sign(issuerKey);
  const raw = seq(tbs, ecdsaSHA256, der(3, Buffer.from([0]), signature));
  return `-----BEGIN CERTIFICATE-----\n${raw.toString('base64').replace(/.{1,64}/g, '$&\n')}-----END CERTIFICATE-----\n`;
}
const ca = generateKeyPairSync('ec', { namedCurve: 'P-256' });
const leaf = generateKeyPairSync('ec', { namedCurve: 'P-256' });
writeFileSync(join(out, 'ca.pem'), certificate('company', ca.publicKey, 'company', ca.privateKey, extension(0x13, seq(yes))));

const log = (line) => appendFileSync(join(out, 'requests.log'), `${line}\n`);
const vendor = createTLSServer({
  key: leaf.privateKey.export({ type: 'pkcs8', format: 'pem' }),
  cert: certificate('vendor.example', leaf.publicKey, 'company', ca.privateKey, extension(0x11, seq(der(0x82, Buffer.from('vendor.example'))))),
  maxVersion: version,
}, (req, res) => {
  log(`${req.socket.getProtocol()} ${req.headers.host}${req.url}`);
  try {
    res.end(readFileSync(join(root, decodeURIComponent(new URL(req.url, 'https://vendor.example').pathname))));
  } catch {
    res.writeHead(404).end();
  }
});

const credentials = `Basic ${Buffer.from('proxy-user:s3cret@word').toString('base64')}`;
const proxy = createServer((_, res) => res.writeHead(400).end());
proxy.on('connect', (req, socket) => {
  socket.on('error', () => {});
  if (req.headers['proxy-authorization'] !== credentials) {
    log('407');
    socket.end('HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm="company"\r\nContent-Length: 0\r\n\r\n');
    return;
  }
  socket.write('HTTP/1.1 200 Connection established\r\n\r\n');
  vendor.emit('connection', socket);
});
proxy.listen(0, '127.0.0.1', () => {
  writeFileSync(join(out, 'port.tmp'), String(proxy.address().port));
  renameSync(join(out, 'port.tmp'), join(out, 'port'));
});
