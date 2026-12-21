import { z } from "zod";

const Contact = z.object({ name: z.string().min(1), email: z.email(), message: z.string().max(2000) });
const sample = Contact.safeParse({ name: "Ada", email: "ada@example.com", message: "Hello" });

export default function ContactPage() {
  return (
    <section>
      <h1 className="text-3xl font-bold">Contact</h1>
      <p>Sample form valid: {String(sample.success)}</p>
      <p>Fields: {Object.keys(Contact.shape).join(", ")}</p>
    </section>
  );
}
