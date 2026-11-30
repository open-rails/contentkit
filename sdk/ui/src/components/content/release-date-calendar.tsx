import { DayPicker } from "react-day-picker";
import { de, enUS, es, ja, ko, zhCN } from "react-day-picker/locale";
import { cn } from "cn";
import { isReleaseDate, localReleaseDate } from "./release-date-picker.js";

const calendarDate = (value: string) => new Date(`${value}T12:00:00`);
const locales = { de, en: enUS, es, ja, ko, zh: zhCN };
const navigationButton = "absolute top-0 flex size-10 items-center justify-center rounded-md border-0 bg-transparent text-inherit hover:bg-muted focus-visible:outline-2 focus-visible:outline-ring aria-disabled:pointer-events-none aria-disabled:opacity-40";

/** ReleaseDatePicker's month grid (react-day-picker), loaded when the picker is first about to open. */
export function ReleaseDateCalendar({ value, limit, language, onSelect }: { value: string; limit: string; language: string; onSelect: (value: string) => void }) {
  const selected = value && isReleaseDate(value, limit) ? calendarDate(value) : undefined;
  const locale = locales[language.split("-")[0] as keyof typeof locales] ?? enUS;
  return <DayPicker key={value || limit} mode="single" required selected={selected} defaultMonth={selected ?? calendarDate(limit)} startMonth={calendarDate("0001-01-01")} endMonth={calendarDate(limit)} disabled={{ after: calendarDate(limit) }} locale={locale} captionLayout="dropdown" navLayout="around" reverseYears autoFocus showOutsideDays onSelect={(date) => {
    const next = localReleaseDate(date);
    if (isReleaseDate(next, limit)) onSelect(next);
  }} classNames={{
    root: "w-fit",
    month: "relative space-y-3",
    month_caption: "flex h-10 items-center justify-center px-10",
    dropdowns: "flex items-center gap-2 text-sm font-medium",
    dropdown_root: "relative rounded-md focus-within:outline-2 focus-within:outline-ring",
    dropdown: "absolute inset-0 size-full cursor-pointer bg-popover text-popover-foreground opacity-0",
    caption_label: "flex items-center gap-1 whitespace-nowrap",
    button_previous: cn(navigationButton, "start-0"),
    button_next: cn(navigationButton, "end-0"),
    chevron: "size-4 fill-current",
    month_grid: "w-full border-collapse",
    weekday: "size-10 text-xs font-normal text-muted-foreground",
    day: "size-10 p-0 text-center",
    day_button: "size-10 rounded-md border-0 bg-transparent font-normal text-inherit outline-none hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring disabled:pointer-events-none",
    selected: "[&>button]:bg-primary [&>button]:text-primary-foreground [&>button:hover]:bg-primary",
    today: "[&>button]:font-bold",
    outside: "text-muted-foreground",
    disabled: "opacity-40",
    hidden: "invisible",
  }} />;
}
