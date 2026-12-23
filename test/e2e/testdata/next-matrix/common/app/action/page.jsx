import { cookies } from "next/headers";
import { redirect } from "next/navigation";

export const dynamic = "force-dynamic";

export default async function Page() {
  const said = (await cookies()).get("said")?.value;
  const secret = "closure"; // sent to the browser encrypted, with the action key
  async function say(form) {
    "use server";
    (await cookies()).set("said", `${secret}-${form.get("word")}`);
    redirect("/action");
  }
  return (
    <form action={say}>
      <input name="word" defaultValue="hi" />
      {`said=${said};`}
    </form>
  );
}
