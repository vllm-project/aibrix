import copy from "../../.generated/zh/excerpts.json";
import { Home } from "../../components/home";

export const metadata = { title: copy.title, description: copy.intro };

export default function Page() {
  return <Home zh/>;
}
