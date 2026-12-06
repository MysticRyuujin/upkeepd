export function docsRequest(request: {
  url: string;
  credentials?: string;
  headers?: Record<string, string>;
}) {
  if (
    new URL(request.url, window.location.href).origin !== window.location.origin
  ) {
    throw new Error(
      "API documentation can only send requests to this instance.",
    );
  }
  request.credentials = "omit";
  return request;
}
