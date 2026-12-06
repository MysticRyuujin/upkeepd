import { expect, it } from "vitest";
import { docsRequest } from "./docs-request";

it("omits browser cookies while retaining explicit token headers", () => {
  const request = docsRequest({
    url: "/api/v1/me",
    headers: { Authorization: "Bearer test" },
  });
  expect(request.credentials).toBe("omit");
  expect(request.headers?.Authorization).toBe("Bearer test");
});

it("refuses requests to another origin", () => {
  expect(() => docsRequest({ url: "https://other.example/api/v1/me" })).toThrow(
    "this instance",
  );
});
