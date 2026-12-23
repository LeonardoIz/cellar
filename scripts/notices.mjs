// Writes THIRD_PARTY_NOTICES.txt: the licence of every Go module and npm package that ships in the image.
// Run it from the repository root after changing a dependency, with web/node_modules installed.
import { execFileSync } from "node:child_process";
import { existsSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { join, relative } from "node:path";

const run = (cmd, args, cwd = ".") => execFileSync(cmd, args, { cwd, encoding: "utf8", maxBuffer: 1 << 26 }).trim().split("\n");
const texts = (dir) =>
  readdirSync(dir)
    .filter((f) => /^(licen[cs]e|copying|notice)/i.test(f))
    .sort()
    .map((f) => readFileSync(join(dir, f), "utf8").replace(/\r\n/g, "\n").trim());

const found = [{ name: `Go standard library ${run("go", ["env", "GOVERSION"])[0]}`, texts: texts(run("go", ["env", "GOROOT"])[0]) }];
const format = "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}\t{{.Dir}}{{end}}{{end}}";
for (const line of new Set(run("go", ["list", "-deps", "-f", format, "./cmd/cellar"]).filter(Boolean))) {
  const [name, dir] = line.split("\t");
  found.push({ name, texts: texts(dir) });
}
const packages = run("npm", ["ls", "--omit=dev", "--all", "--parseable"], "web").filter((d) => relative("web", d).includes("node_modules"));
for (const dir of new Set(packages)) {
  if (!existsSync(join(dir, "package.json"))) continue;
  const { name, version, license } = JSON.parse(readFileSync(join(dir, "package.json"), "utf8"));
  const t = texts(dir);
  found.push({ name: `${name} ${version}`, texts: t.length ? t : [`Licensed under ${license ?? "unknown terms"}. The package includes no licence file.`] });
}

const groups = new Map(); // identical texts are printed once
for (const { name, texts: t } of found) {
  if (!t.length) throw new Error(`${name} has no licence file`);
  const text = t.join("\n\n");
  groups.set(text, [...(groups.get(text) ?? []), name]);
}
const rule = "=".repeat(80);
const body = [...groups].map(([text, names]) => `${rule}\n${[...new Set(names)].sort().join("\n")}\n${rule}\n\n${text}\n`).join("\n");
writeFileSync("THIRD_PARTY_NOTICES.txt", `Cellar includes the following third-party software.\n\n${body}`);
console.log(`${found.length} components, ${groups.size} distinct texts`);
