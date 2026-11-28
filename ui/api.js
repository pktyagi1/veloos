// api.js - the single place where the browser talks to the velod server.
//
// Every screen uses one shared ApiClient instead of calling fetch() directly.
// That keeps three details in one reusable spot:
//   1. Sending JSON bodies with the right Content-Type.
//   2. Adding the CSRF token to requests that change data.
//   3. Turning server errors ({"error": {"message": ...}}) into JavaScript errors.
// UI components therefore never need to know how authentication works.

/**
 * An error returned by the server. It keeps the HTTP status code so callers can
 * react to specific cases, e.g. 401 means "session expired, show the login page".
 */
export class ApiError extends Error {
  /**
   * @param {number} status  HTTP status code, e.g. 401 or 503.
   * @param {string} message Human-readable explanation from the server.
   */
  constructor(status, message) {
    super(message);
    this.status = status;
  }
}

/** Sends requests to the VeloOS JSON API. Create one and share it. */
export class ApiClient {
  /**
   * CSRF token received at login. The server rejects data-changing requests
   * without it. The session cookie itself is handled by the browser.
   */
  csrfToken = "";

  /**
   * Sends one API request and returns the parsed JSON response.
   *
   * @param {string} path  e.g. "/api/v1/containers"
   * @param {{method?: string, body?: any}} [options]  HTTP method (default GET)
   *        and an optional value to send as JSON.
   * @returns {Promise<any>} The response data, or undefined for "204 No Content".
   * @throws {ApiError} When the server answers with an error status.
   *
   * @example
   *   const list = await api.request("/api/v1/containers");
   *   await api.request("/api/v1/containers/web/start", { method: "POST" });
   */
  async request(path, { method = "GET", body } = {}) {
    const headers = {};
    if (body !== undefined) headers["Content-Type"] = "application/json";
    // Only data-changing requests need the CSRF token (see internal/api protect()).
    if (method !== "GET" && this.csrfToken) {
      headers["X-CSRF-Token"] = this.csrfToken;
    }
    const response = await fetch(path, {
      method,
      headers,
      credentials: "same-origin", // send our session cookie, but only to our own server
      cache: "no-store", // always fetch fresh data
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    // 204 means success with no body, so there is nothing to parse.
    if (response.status === 204) return;
    const data = await response.json();
    if (!response.ok) {
      // "?." safely returns undefined if data.error does not exist.
      throw new ApiError(response.status, data.error?.message || `HTTP ${response.status}`);
    }
    return data;
  }
}
