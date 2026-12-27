import { defineMessages } from "@/i18n/messages";

/** The panel that shows a web page beside a Room. */
export const urlPreviewMessages = defineMessages("urlPreview", {
  forward: "Forward",
  reload: "Reload",
  urlAddress: "URL address",
  enterUrl: "Enter URL",
  openInNewTab: "Open in new tab",
  invalidUrl: "Enter a valid HTTP(S) URL without credentials.",
  enterUrlToPreview: "Enter a URL to preview.",
  openInBrowserTab: "Open this address in a browser tab to view it.",
  openSiteInNewTab: "Open this site in a new tab",
  siteRefusesFrame: "{host} does not allow being shown in the app.",
  checkingSite: "Checking whether this site can be shown here.",
  loadingPage: "Loading page",
  loadFailedTitle: "Couldn't load this page",
  loadFailedDns:
    "Couldn't find the server for {host}. Check the address or your network connection.",
  loadFailedNetwork:
    "Couldn't connect to {host}. Check your network connection and try again.",
  loadFailedCertificate: "Couldn't verify the security certificate for {host}.",
  loadFailedTimeout: "{host} took too long to respond.",
  loadFailedUnknown: "Couldn't load {host}.",
  loadFailedGeneric:
    "Check the address or your network connection and try again.",
  // The name of the frame that shows the page.
  previewTitle: "Preview {url}",
});
