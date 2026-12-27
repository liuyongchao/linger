// Load @noble/hashes on demand so artifact digest helpers stay off the initial
// JavaScript load graph until a download or upload hashes content.
export async function loadSha256() {
  const [{ sha256 }, { bytesToHex }] = await Promise.all([
    import("@noble/hashes/sha2.js"),
    import("@noble/hashes/utils.js"),
  ]);
  return { bytesToHex, sha256 };
}

export async function digestBlobSha256(blob: Blob) {
  const { bytesToHex, sha256 } = await loadSha256();
  const digest = sha256.create();
  if (typeof blob.stream !== "function") {
    // JSDOM and older WebViews lack Blob.stream(); current browsers stay on the
    // incremental path below.
    digest.update(new Uint8Array(await blob.arrayBuffer()));
    return bytesToHex(digest.digest());
  }

  const reader = blob.stream().getReader();

  try {
    while (true) {
      const chunk = await reader.read();
      if (chunk.done) {
        break;
      }
      digest.update(chunk.value);
    }
  } finally {
    reader.releaseLock();
  }

  return bytesToHex(digest.digest());
}
