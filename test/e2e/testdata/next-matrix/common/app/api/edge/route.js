// The build puts the cache handler into edge bundles too.
export const runtime = "edge";

export async function GET() {
  return new Response("edge");
}
