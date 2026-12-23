import { NextResponse } from "next/server";

export function middleware(req) {
  const res = req.nextUrl.pathname === "/rewritten" ? NextResponse.rewrite(new URL("/ssr?q=rewritten", req.url)) : NextResponse.next();
  res.headers.set("x-from-proxy", "1");
  return res;
}
