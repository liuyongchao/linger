import { describe, expect, it } from "vitest";

import {
  MAX_DOCUMENT_PREVIEW_URL_LENGTH,
  parseDocumentPreviewUrl,
} from "./document-preview-url.js";

describe("parseDocumentPreviewUrl", () => {
  it("parses valid single-segment, nested slash, and encoded-slash capability URLs", () => {
    expect(
      parseDocumentPreviewUrl(
        "http://127.0.0.1:7799/v0/document-previews/tok-1/index.html?v=1",
      ),
    ).toEqual({
      href: "http://127.0.0.1:7799/v0/document-previews/tok-1/index.html?v=1",
      origin: "http://127.0.0.1:7799",
      token: "tok-1",
      sessionRoot: "http://127.0.0.1:7799/v0/document-previews/tok-1/",
      canonicalPath: "index.html",
      leafFilename: "index.html",
    });

    const nested = parseDocumentPreviewUrl(
      "https://preview.example.test/v0/document-previews/tok-2/sub/app%20page.html",
    );
    expect(nested).toEqual({
      href: "https://preview.example.test/v0/document-previews/tok-2/sub/app%20page.html",
      origin: "https://preview.example.test",
      token: "tok-2",
      sessionRoot: "https://preview.example.test/v0/document-previews/tok-2/",
      canonicalPath: "sub/app page.html",
      leafFilename: "app page.html",
    });

    // TeamHub Create() preserves single-segment percent-encoding (`url.PathEscape`)
    // so relative siblings resolve in the entry Document's parent folder.
    const encodedSlash = parseDocumentPreviewUrl(
      "http://127.0.0.1:7799/v0/document-previews/tok-3/site%2Findex.html",
    );
    expect(encodedSlash).toEqual({
      href: "http://127.0.0.1:7799/v0/document-previews/tok-3/site%2Findex.html",
      origin: "http://127.0.0.1:7799",
      token: "tok-3",
      sessionRoot: "http://127.0.0.1:7799/v0/document-previews/tok-3/",
      canonicalPath: "site/index.html",
      leafFilename: "index.html",
    });

    // Literal percent signs in filenames remain allowed after single decode.
    expect(
      parseDocumentPreviewUrl(
        "http://127.0.0.1:7799/v0/document-previews/tok-4/Q3-100%25-report.html",
      ),
    ).toMatchObject({
      canonicalPath: "Q3-100%-report.html",
      leafFilename: "Q3-100%-report.html",
    });
  });

  it("rejects non-http(s), credentials, oversized URLs, missing leaves, traversal, backslashes, and double-encoded residue", () => {
    expect(
      parseDocumentPreviewUrl("file:///v0/document-previews/tok/index.html"),
    ).toBeNull();
    expect(
      parseDocumentPreviewUrl("blob:http://127.0.0.1:3100/abc"),
    ).toBeNull();
    expect(
      parseDocumentPreviewUrl(
        "http://user:pass@127.0.0.1:7799/v0/document-previews/tok/index.html",
      ),
    ).toBeNull();
    expect(
      parseDocumentPreviewUrl(
        "http://127.0.0.1:7799/v0/document-previews/tok/",
      ),
    ).toBeNull();
    expect(
      parseDocumentPreviewUrl(
        "http://127.0.0.1:7799/v0/document-previews/tok/site%2F..%2Fsecret.html",
      ),
    ).toBeNull();
    expect(
      parseDocumentPreviewUrl(
        "http://127.0.0.1:7799/v0/document-previews/tok/site%2F.%2Findex.html",
      ),
    ).toBeNull();
    expect(
      parseDocumentPreviewUrl(
        "http://127.0.0.1:7799/v0/document-previews/tok/site%2F%2Findex.html",
      ),
    ).toBeNull();
    expect(
      parseDocumentPreviewUrl(
        "http://127.0.0.1:7799/v0/document-previews/tok/%2Findex.html",
      ),
    ).toBeNull();
    expect(
      parseDocumentPreviewUrl(
        "http://127.0.0.1:7799/v0/document-previews/tok/%252e%252e/secret.html",
      ),
    ).toBeNull();
    expect(
      parseDocumentPreviewUrl(
        "http://127.0.0.1:7799/v0/document-previews/tok/a%5Cb.html",
      ),
    ).toBeNull();
    expect(
      parseDocumentPreviewUrl(
        `http://127.0.0.1:7799/v0/document-previews/tok/${"a".repeat(MAX_DOCUMENT_PREVIEW_URL_LENGTH)}.html`,
      ),
    ).toBeNull();
    expect(parseDocumentPreviewUrl(123)).toBeNull();
  });
});
