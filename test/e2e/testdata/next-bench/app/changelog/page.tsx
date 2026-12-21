import { format } from "date-fns";

const entries = [
  { date: new Date(2026, 11, 1), text: "Faster warm builds" },
  { date: new Date(2026, 10, 12), text: "Rollbacks" },
  { date: new Date(2026, 9, 3), text: "First release" },
];

export default function Changelog() {
  return (
    <section>
      <h1 className="text-3xl font-bold">Changelog</h1>
      <ul>
        {entries.map((e) => (
          <li key={e.text}>
            <time>{format(e.date, "d MMM yyyy")}</time>: {e.text}
          </li>
        ))}
      </ul>
    </section>
  );
}
