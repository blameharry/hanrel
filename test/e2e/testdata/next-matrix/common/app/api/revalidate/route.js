import { revalidatePath, revalidateTag } from "next/cache";

export async function POST(req) {
  const q = new URL(req.url).searchParams;
  if (q.get("tag")) revalidateTag(q.get("tag"), { expire: 0 }); // 14 and 15 ignore the second argument
  if (q.get("path")) revalidatePath(q.get("path"));
  return new Response("ok");
}
