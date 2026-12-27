import { QueueSignalCarburetor } from "./QueueSignalCarburetor";

// client-only SPA: one store per page
const createSignal = () => new QueueSignalCarburetor({ version: 0 });
export const queueSignal = createSignal();
