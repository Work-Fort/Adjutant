// SPDX-License-Identifier: Apache-2.0

// Reads the files named by ADJUTANT_PROXY_FILE and ADJUTANT_EXTRA_CA_FILE for
// entrypoint.sh, with the same rules as the Adjutant runners
// (acp/internal/network). Usage: network.mjs <folder for certificate bundles>
//
// Prints NUL-terminated records: "set NAME=value", "unset NAME" and "hide text"
// (which must not get into logs). Exits with 3 if the proxy file cannot be used
// and with 4 for the certificates. Messages never contain what is in the proxy
// file.
import { X509Certificate } from 'node:crypto';
import { readFileSync, writeFileSync } from 'node:fs';
import { join, resolve } from 'node:path';

const env = process.env;
const serviceVars = ['HIVE_URL', 'FLOW_URL', 'COMBINE_URL', 'COMBINE_SERVER_URL', 'SHARKFIN_DAEMON', 'SHARKFIN_URL', 'NEXUS_URL'];
const systemCAFiles = [
  '/etc/ssl/certs/ca-certificates.crt',
  '/etc/pki/tls/certs/ca-bundle.crt',
  '/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem',
  '/etc/ssl/ca-bundle.pem',
  '/etc/ssl/cert.pem',
];

const records = [];
const set = (name, value) => records.push(value ? `set ${name}=${value}` : `unset ${name}`);

class Invalid extends Error {}

function read(path) {
  try {
    return readFileSync(path, 'utf8');
  } catch (err) {
    throw new Invalid(`cannot read ${path} (${err.code})`);
  }
}

function parseProxy(name, raw) {
  const invalid = new Invalid(`${name} is not a valid proxy URL: it needs http:// or https:// and a host, and special characters in the user name and password must be URL-encoded`);
  // The URL class repairs too much, so check the form first.
  const parts = /^https?:\/\/(?:([\w.~!$&'()*+,;=:%-]*)@)?(\[[0-9A-Fa-f:.]+\]|[^\s/?#@:[\]"'<>\\]+)(:[0-9]*)?\/?$/.exec(raw);
  if (!parts) throw invalid;
  const [, userinfo = '', host, port = ''] = parts;
  const colon = userinfo.indexOf(':');
  const encodedUser = colon < 0 ? userinfo : userinfo.slice(0, colon);
  const encodedPassword = colon < 0 ? '' : userinfo.slice(colon + 1);
  try {
    new URL(raw);
    const plain = `${decodeURIComponent(encodedUser)}:${decodeURIComponent(encodedPassword)}`;
    // Without a password, the user name can be an access token.
    const secret = encodedPassword || encodedUser;
    return [raw, host + port, host, host.replace(/[[\]]/g, ''), host.toLowerCase(),
      ...(secret ? [userinfo, plain, secret, decodeURIComponent(secret), Buffer.from(plain).toString('base64')] : [])];
  } catch {
    throw invalid;
  }
}

function setupProxy(path) {
  const values = {};
  read(path).split('\n').forEach((line, i) => {
    if (line === '') return;
    const [, name, value] = /^(HTTP_PROXY|HTTPS_PROXY|NO_PROXY)=(.*)$/s.exec(line) ?? [];
    if (!name) throw new Invalid(`line ${i + 1} is not HTTP_PROXY=, HTTPS_PROXY= or NO_PROXY= with a value`);
    if (/\p{Cc}/u.test(value)) throw new Invalid(`${name} contains a control character, such as a Windows line ending`);
    if (name in values) throw new Invalid(`${name} is there twice`);
    values[name] = value;
  });
  const hidden = new Set();
  for (const name of ['HTTP_PROXY', 'HTTPS_PROXY']) {
    if (values[name]) parseProxy(name, values[name]).forEach((text) => hidden.add(text));
  }
  if (hidden.size === 0) throw new Invalid('the file has neither HTTP_PROXY nor HTTPS_PROXY');

  values.NO_PROXY = noProxyList((values.NO_PROXY ?? '').split(','));
  // The file replaces all proxy variables. Programs differ in which case they read.
  for (const name of ['HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'NO_PROXY']) {
    set(name, values[name]);
    set(name.toLowerCase(), values[name]);
  }
  // Longest first, so that no part of a longer text is left.
  for (const text of [...hidden].sort((a, b) => b.length - a.length)) records.push(`hide ${text}`);
}

// This machine, also as containers see it, and the WorkFort services are always
// reached directly.
function noProxyList(hosts) {
  const services = serviceVars.flatMap((name) => {
    const raw = (env[name] ?? '').trim();
    try {
      return [new URL(raw.includes('://') ? raw : `https://${raw}`).hostname.replace(/[[\]]/g, '')];
    } catch {
      return [];
    }
  });
  const list = new Map();
  for (const host of [...hosts, 'localhost', '127.0.0.1', '::1', 'host.docker.internal', 'host.containers.internal', ...services].map((h) => h.trim())) {
    if (host === '*') return '*'; // curl only understands it alone
    if (host && !list.has(host.toLowerCase())) list.set(host.toLowerCase(), host);
  }
  return [...list.values()].join(',');
}

const certificates = (pem) => pem.match(/-----BEGIN CERTIFICATE-----[^-]*-----END CERTIFICATE-----/g) ?? [];

function existingCertificates(path) {
  try {
    return path ? certificates(readFileSync(path, 'utf8')) : [];
  } catch {
    return [];
  }
}

function setupCertificates(path, dir) {
  const pem = read(path);
  const extra = certificates(pem);
  if (extra.length !== pem.split('-----BEGIN ').length - 1) {
    throw new Invalid('the file contains something that is not a certificate, or a damaged one');
  }
  if (extra.length === 0) throw new Invalid('the file contains no certificates');
  extra.forEach((cert, i) => {
    try {
      new X509Certificate(cert);
    } catch {
      throw new Invalid(`certificate ${i + 1} is not valid`);
    }
  });

  // Without the normal certificates, the bundle would replace them.
  const normal = [env.SSL_CERT_FILE, ...systemCAFiles].map(existingCertificates).find((certs) => certs.length > 0);
  if (!normal) throw new Invalid('the normal certificates of this system were not found');

  const write = (name, certs) => {
    const file = join(dir, name);
    try {
      writeFileSync(file, `${[...new Set(certs)].join('\n')}\n`, { mode: 0o600 });
    } catch (err) {
      throw new Invalid(`cannot write the certificates (${err.code})`);
    }
    return file;
  };
  const bundle = write('ca-bundle.pem', [...normal, ...extra, ...existingCertificates(env.CURL_CA_BUNDLE)]);
  set('SSL_CERT_FILE', bundle); // OpenSSL, Go
  set('CURL_CA_BUNDLE', bundle);
  // Node.js adds this file to the certificates it has built in.
  const node = existingCertificates(env.NODE_EXTRA_CA_CERTS);
  set('NODE_EXTRA_CA_CERTS', node.length > 0 ? write('node-extra-ca.pem', [...node, ...extra]) : resolve(path));
}

for (const [name, setup, exitCode] of [
  ['ADJUTANT_PROXY_FILE', setupProxy, 3],
  ['ADJUTANT_EXTRA_CA_FILE', setupCertificates, 4],
]) {
  const path = (env[name] ?? '').trim();
  try {
    if (path) setup(path, resolve(process.argv[2]));
  } catch (err) {
    // Other errors could repeat the proxy file.
    console.error(`tools-updater: ${name}: ${err instanceof Invalid ? err.message : 'unexpected error'}`);
    process.exit(exitCode);
  }
}
process.stdout.write(records.map((record) => `${record}\0`).join(''));
