export function GET(req) {
  return new Response(null, { status: 302, headers: { Location: new URL(req.url).searchParams.get("to") } });
}
