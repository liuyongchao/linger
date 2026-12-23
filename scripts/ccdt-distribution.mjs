// Stages the pinned ccdt (apps/computer/ccdt/ccdt.json) for a Computer target:
// downloads the official CC Desk Tunnel package once, checks its SHA-256, and
// unpacks it to <bundle>/ccdt/ without ccdt's own Node and installer scripts.
// The Computer release (prepare-local-computer-release.mjs) and the Windows
// desktop package (apps/desktop/packaging/win/package.py) both use it.
//
//   node scripts/ccdt-distribution.mjs --target win32-x64 --output <bundle> [--without-pwsh]
//
// --without-pwsh leaves out ccdt's PowerShell 7 (vendor/pwsh) for a bundle
// that brings its own in runtime/pwsh, as the Windows desktop app does; the
// daemon then points ccdt at that one (CCDT_POWERSHELL).
import { createHash } from "node:crypto";
import { createReadStream, createWriteStream } from "node:fs";
import { mkdir, readFile, rename, rm, stat, writeFile } from "node:fs/promises";
import { createRequire } from "node:module";
import path from "node:path";
import process from "node:process";
import { pipeline } from "node:stream/promises";
import { Readable } from "node:stream";
import { fileURLToPath, pathToFileURL } from "node:url";
import { createGunzip } from "node:zlib";

const repositoryRoot = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "..",
);
const requireComputerBuildDependency = createRequire(
  pathToFileURL(path.join(repositoryRoot, "apps/computer/package.json")),
);

export const CCDT_MANIFEST = path.join(
  repositoryRoot,
  "apps/computer/ccdt/ccdt.json",
);

// Left out of every package: Linger brings its own Node, and nothing installs
// ccdt on the PATH.
const OMITTED = new Set([
  "ccdt/node",
  "ccdt/node.exe",
  "ccdt/ccdt",
  "ccdt/ccdt.cmd",
  "ccdt/bin/ccdt",
  "ccdt/install.sh",
  "ccdt/install.ps1",
]);

export const readCcdtManifest = async () => {
  const manifest = JSON.parse(await readFile(CCDT_MANIFEST, "utf8"));
  if (
    manifest.schema_version !== 2 ||
    typeof manifest.version !== "string" ||
    !/^https:\/\//u.test(manifest.release_url ?? "") ||
    typeof manifest.targets !== "object"
  )
    throw new Error("Bundled ccdt manifest is invalid.");
  for (const [target, item] of Object.entries(manifest.targets)) {
    if (
      !/^ccdt-[0-9A-Za-z.-]+\.(zip|tar\.gz)$/u.test(item.archive ?? "") ||
      !/^[0-9a-f]{64}$/u.test(item.sha256 ?? "")
    )
      throw new Error(`Bundled ccdt manifest entry is invalid: ${target}.`);
  }
  return manifest;
};

const cacheDirectory = () =>
  process.env.LINGER_CCDT_DISTRIBUTION_CACHE?.trim() ||
  path.join(repositoryRoot, ".linger-runtime", "ccdt-distributions");

const sha256 = async (file) => {
  const hash = createHash("sha256");
  await pipeline(createReadStream(file), hash);
  return hash.digest("hex");
};

/** The checked package for a target, downloaded on first use. */
export const ensureCcdtArchive = async (manifest, target) => {
  const item = manifest.targets[target];
  if (!item) return undefined;
  const directory = cacheDirectory();
  const archive = path.join(directory, item.archive);
  if (
    (await stat(archive).catch(() => undefined)) &&
    (await sha256(archive)) === item.sha256
  )
    return archive;
  await mkdir(directory, { recursive: true });
  const partial = `${archive}.${process.pid}.partial`;
  const response = await fetch(`${manifest.release_url}/${item.archive}`);
  if (!response.ok || !response.body)
    throw new Error(
      `Downloading ${item.archive} failed: HTTP ${response.status}.`,
    );
  await pipeline(Readable.fromWeb(response.body), createWriteStream(partial));
  if ((await sha256(partial)) !== item.sha256) {
    await rm(partial, { force: true });
    throw new Error(`${item.archive} does not match its pinned SHA-256.`);
  }
  await rename(partial, archive);
  return archive;
};

// Only ccdt/ files, never outside it, and no links.
const destinationOf = (bundle, name) => {
  const normalized = name.replace(/\\/gu, "/");
  if (
    !normalized.startsWith("ccdt/") ||
    normalized.split("/").some((part) => part === ".." || part === "")
  )
    throw new Error(`ccdt package entry is invalid: ${name}.`);
  return path.join(bundle, ...normalized.split("/"));
};

const extractZip = async (archivePath, bundle, keep) => {
  const yauzl = requireComputerBuildDependency("yauzl");
  const files = [];
  await new Promise((resolve, reject) => {
    yauzl.open(archivePath, { lazyEntries: true }, (error, archive) => {
      if (error) return reject(error);
      const fail = (failure) => {
        archive.close();
        reject(failure);
      };
      archive.once("error", fail);
      archive.once("end", resolve);
      archive.on("entry", (entry) => {
        if (entry.fileName.endsWith("/")) return archive.readEntry();
        const name = entry.fileName.replace(/\\/gu, "/");
        if (!keep(name)) return archive.readEntry();
        const mode = entry.externalFileAttributes >>> 16;
        if ((mode & 0o170000) === 0o120000)
          return fail(new Error(`ccdt package entry is a link: ${name}.`));
        let output;
        try {
          output = destinationOf(bundle, name);
        } catch (failure) {
          return fail(failure);
        }
        archive.openReadStream(entry, (readError, stream) => {
          if (readError) return fail(readError);
          void (async () => {
            await mkdir(path.dirname(output), { recursive: true });
            await pipeline(
              stream,
              createWriteStream(output, { flags: "wx", mode: 0o644 }),
            );
            files.push(name);
            archive.readEntry();
          })().catch(fail);
        });
      });
      archive.readEntry();
    });
  });
  return files;
};

const extractTarGz = async (archivePath, bundle, keep) => {
  const tarStream = requireComputerBuildDependency("tar-stream");
  const files = [];
  const unpack = tarStream.extract();
  unpack.on("entry", (header, entry, next) => {
    const name = header.name.replace(/^\.\//u, "");
    const skip = () => {
      entry.resume();
      entry.once("end", next);
    };
    if (header.type === "directory" || !keep(name)) return skip();
    if (header.type !== "file") {
      unpack.destroy(new Error(`ccdt package entry is not a file: ${name}.`));
      return;
    }
    void (async () => {
      const output = destinationOf(bundle, name);
      const mode = header.mode & 0o111 ? 0o755 : 0o644;
      await mkdir(path.dirname(output), { recursive: true });
      await pipeline(entry, createWriteStream(output, { flags: "wx", mode }));
      files.push(name);
      next();
    })().catch((error) => unpack.destroy(error));
  });
  await pipeline(createReadStream(archivePath), createGunzip(), unpack);
  return files;
};

/**
 * Unpacks the pinned ccdt for target into bundle/ccdt/ and returns the
 * bundle-relative entries, or [] for a target without a ccdt package.
 */
export const stageCcdt = async (
  bundle,
  target,
  { withoutPwsh = false } = {},
) => {
  const manifest = await readCcdtManifest();
  const archive = await ensureCcdtArchive(manifest, target);
  if (!archive) return [];
  const item = manifest.targets[target];
  const keep = (name) =>
    !OMITTED.has(name) &&
    !(withoutPwsh && name.startsWith("ccdt/vendor/pwsh/"));
  await rm(path.join(bundle, "ccdt"), { recursive: true, force: true });
  const files = item.archive.endsWith(".zip")
    ? await extractZip(archive, bundle, keep)
    : await extractTarGz(archive, bundle, keep);
  if (!files.includes("ccdt/ccdt.mjs"))
    throw new Error(`${item.archive} has no ccdt/ccdt.mjs.`);
  if (
    target.startsWith("win32-") &&
    !files.includes("ccdt/vendor/openssh/ccdt-sshd.exe")
  )
    throw new Error(
      `${item.archive} has no ccdt/vendor/openssh/ccdt-sshd.exe.`,
    );
  await writeFile(
    path.join(bundle, "ccdt/ccdt.json"),
    `${JSON.stringify({ version: manifest.version, target, archive: item.archive, sha256: item.sha256 }, null, 2)}\n`,
    { mode: 0o644 },
  );
  return ["ccdt/ccdt.json", ...files].sort();
};

const main = async () => {
  const value = (flag) => {
    const index = process.argv.indexOf(flag);
    return index > 0 ? process.argv[index + 1] : undefined;
  };
  const target = value("--target");
  const output = value("--output");
  if (!target || !output)
    throw new Error(
      "Usage: node scripts/ccdt-distribution.mjs --target <target> --output <bundle>",
    );
  const entries = await stageCcdt(path.resolve(output), target, {
    withoutPwsh: process.argv.includes("--without-pwsh"),
  });
  if (entries.length === 0) throw new Error(`No ccdt package for ${target}.`);
  console.log(`Staged ccdt for ${target}: ${entries.length} files.`);
};

if (
  process.argv[1] &&
  path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)
) {
  await main();
}
