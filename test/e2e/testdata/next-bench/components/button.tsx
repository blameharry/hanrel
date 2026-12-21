import { cva, type VariantProps } from "class-variance-authority";
import { cn } from "@/lib/utils";

const button = cva("inline-flex items-center gap-2 rounded-md px-4 py-2 text-sm font-medium", {
  variants: {
    intent: {
      primary: "bg-black text-white hover:bg-neutral-800",
      ghost: "border border-neutral-300 hover:bg-neutral-100",
    },
  },
  defaultVariants: { intent: "primary" },
});

export function Button({
  className,
  intent,
  ...props
}: React.ButtonHTMLAttributes<HTMLButtonElement> & VariantProps<typeof button>) {
  return <button className={cn(button({ intent }), className)} {...props} />;
}
