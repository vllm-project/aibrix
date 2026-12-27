import { guide } from "../lib/source";
import { Home } from "../components/home/home";

const { hero: title, description } = guide("en").data;
export const metadata = { title, description };

export default function Page() {
  return <Home zh={false}/>;
}
