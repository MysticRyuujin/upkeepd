import { describe, expect, it } from "vitest";
import { describeLink } from "./linkKind";

describe("describeLink", () => {
  it.each([
    [
      "https://drive.google.com/drive/folders/1ExampleFolderIdExampleFolderId00",
      "folder",
      "Google Drive folder",
    ],
    [
      "https://drive.google.com/drive/u/1/folders/abc?usp=sharing",
      "folder",
      "Google Drive folder",
    ],
    [
      "https://drive.google.com/file/d/1ExampleFileIdExampleFileIdExamp0/view?usp=drivesdk",
      "file",
      "Google Drive file",
    ],
    ["https://drive.google.com/open?id=abc", "file", "Google Drive"],
    ["https://docs.google.com/document/d/abc/edit", "document", "Google Doc"],
    [
      "https://docs.google.com/spreadsheets/d/abc/edit#gid=0",
      "spreadsheet",
      "Google Sheet",
    ],
    [
      "https://docs.google.com/presentation/d/abc/edit",
      "slides",
      "Google Slides",
    ],
    [
      "https://docs.google.com/forms/d/e/abc/viewform",
      "document",
      "Google Form",
    ],
    ["https://www.zillow.com/homedetails/x/1_zpid/", "link", "zillow.com"],
    ["not a url", "link", "Link"],
  ])("%s is a %s", (url, kind, label) => {
    expect(describeLink(url)).toEqual({ kind, label });
  });

  it("treats a missing URL as a plain link", () => {
    expect(describeLink(null)).toEqual({ kind: "link", label: "Link" });
  });
});
