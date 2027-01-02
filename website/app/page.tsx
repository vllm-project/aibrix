import { localizedAlternates } from "../lib/metadata";
import { guide } from "../lib/source";
import { Home } from "../components/home";

export const metadata = {
  title: { absolute: "AIBrix — Control Plane for LLM Inference on Kubernetes" },
  description: guide("en").data.description,
  alternates: localizedAlternates("/"),
};

export default function Page() {
  return <Home zh={false}/>;
}
