const CORS_HEADERS = {
  "Access-Control-Allow-Origin": "*",
  "Access-Control-Allow-Methods": "GET, POST, OPTIONS",
  "Access-Control-Allow-Headers": "Content-Type, Authorization",
};

function isExplorerApiPath(pathname) {
  return (
    pathname === "/api" ||
    pathname.startsWith("/api/") ||
    pathname === "/socket" ||
    pathname.startsWith("/socket/") ||
    pathname === "/sitemap.xml" ||
    pathname.startsWith("/auth/") ||
    pathname === "/graphql" ||
    pathname === "/graphiql"
  );
}

export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    const host = url.hostname.toLowerCase();
    const originBase = (env.ORIGIN_HOST || "http://136-69-193-123.sslip.io").replace(/\/+$/, "");

    // Handle CORS preflight cleanly for RPC, API, and main domain /api & /rpc routes
    if (request.method === "OPTIONS" && (host.startsWith("rpc.") || host.startsWith("api.") || host === "bunkerpq.ai" || host === "www.bunkerpq.ai")) {
      return new Response(null, { status: 204, headers: CORS_HEADERS });
    }

    let targetPath = url.pathname;
    let addCors = false;
    let noStore = false;

    if (host.startsWith("rpc.")) {
      addCors = true;
      noStore = true;
      if (url.pathname === "/" || url.pathname === "" || url.pathname === "/rpc") {
        targetPath = "/rpc";
      } else if (url.pathname === "/subnet-9001" || url.pathname === "/rpc/subnet-9001" || url.pathname === "/9001" || url.pathname === "/rpc/9001") {
        targetPath = "/rpc/subnet-9001";
      } else if (url.pathname === "/subnet-9002" || url.pathname === "/rpc/subnet-9002" || url.pathname === "/9002" || url.pathname === "/rpc/9002") {
        targetPath = "/rpc/subnet-9002";
      } else if (url.pathname === "/subnet-9003" || url.pathname === "/rpc/subnet-9003" || url.pathname === "/9003" || url.pathname === "/rpc/9003") {
        targetPath = "/rpc/subnet-9003";
      } else {
        targetPath = url.pathname;
      }
    } else if (host.startsWith("api.")) {
      addCors = true;
      noStore = true;
      if (url.pathname === "/" || url.pathname === "") {
        targetPath = "/api/network";
      } else if (url.pathname.startsWith("/api/") || url.pathname.startsWith("/rpc")) {
        targetPath = url.pathname;
      } else {
        targetPath = "/api" + url.pathname;
      }
    } else if (host.startsWith("explorer.")) {
      if (isExplorerApiPath(url.pathname)) {
        targetPath = "/__bs_api" + url.pathname;
        noStore = true;
      } else {
        targetPath = "/__bs_ui" + url.pathname;
      }
    } else if (host === "bunkerpq.ai" || host === "www.bunkerpq.ai") {
      addCors = true;
      noStore = true;
      targetPath = url.pathname;
    }

    const upstreamUrl = originBase + targetPath + url.search;

    const fwdHeaders = new Headers(request.headers);
    fwdHeaders.delete("host");
    fwdHeaders.set("X-Forwarded-Host", url.host);
    fwdHeaders.set("X-Forwarded-Proto", "https");

    const init = {
      method: request.method,
      headers: fwdHeaders,
      redirect: "manual",
    };
    if (request.method !== "GET" && request.method !== "HEAD") {
      init.body = request.body;
    }

    const resp = await fetch(upstreamUrl, init);

    // WebSocket upgrades must be returned directly without cloning/rebuilding Response
    if (resp.status === 101 && resp.webSocket) {
      return resp;
    }

    const outHeaders = new Headers(resp.headers);
    if (addCors) {
      outHeaders.set("Access-Control-Allow-Origin", "*");
      outHeaders.set("Access-Control-Allow-Methods", "GET, POST, OPTIONS");
      outHeaders.set("Access-Control-Allow-Headers", "Content-Type, Authorization");
    }
    if (noStore) {
      outHeaders.set("Cache-Control", "no-store");
    }

    return new Response(resp.body, {
      status: resp.status,
      statusText: resp.statusText,
      headers: outHeaders,
    });
  },
};
