import { revalidatePath, revalidateTag } from "next/cache";

export async function POST(req) {
  const q = new URL(req.url).searchParams;
  if (q.get("tag")) revalidateTag(q.get("tag"), q.get("profile") ?? { expire: 0 });
  if (q.get("path")) revalidatePath(q.get("path"));
  return new Response("ok");
}
