// Routes a single message content part to its renderer.

import { memo } from "react";
import type { ContentPart } from "../../../../domain/types";
import { SubAgentBlock } from "../subagent/SubAgentBlock";
import { AskQuestionBlock } from "../states/AskQuestionBlock";
import { FinishErrorBlock } from "../../../shared/notices/FinishErrorBlock";
import { StreamPausedBlock } from "../../../shared/notices/StreamPausedBlock";
import { TextBlock } from "../../../shared/markdown/TextBlock";
import { ThinkingPart } from "../content/ThinkingPart";
import { ToolCallBlock } from "../tools/ToolCallBlock";
import { ToolResultBlock } from "../tools/ToolResultBlock";
import { agentPrompt } from "./agentPrompt";
import { parseAwaitingAnswer } from "../states/parseAwaitingAnswer";

/** Props of the part router. */
interface IPartProps {
  part: ContentPart;
  index: number;
  isUser: boolean;
  messageID: string;
  thinkingDone: boolean;
  partialWorkDone: boolean;
  model?: string;
  effort?: string;
  sessionID?: string;
}

/** Part router: picks the renderer for one message part. */
export const Part = memo(function Part({
  part, index, isUser, messageID, thinkingDone, partialWorkDone, model, effort, sessionID,
}: IPartProps) {
  switch (part.type) {
    case "text":     return <TextBlock text={part.Text} isUser={isUser} />;
    case "thinking":
      return (
        <ThinkingPart
          thinking={part.Thinking}
          messageID={messageID}
          partIndex={index}
          done={thinkingDone}
          model={model}
          effort={effort}
          sessionID={sessionID}
        />
      );
    case "tool_call": {
      if (part.Name === "agent") {
        return <SubAgentBlock messageID={messageID} toolCallID={part.ID} prompt={agentPrompt(part.Input)} />;
      }
      // No `running` here: this router renders one part in isolation and
      // the result lives on a separate role=tool message, so there is no
      // pairing to derive "still running" from. (Tool parts of assistant
      // messages route through ToolActivityGroup/ActionRow, which pair
      // results; this branch is the defensive path.)
      return <ToolCallBlock name={part.Name} input={part.Input} />;
    }
    case "tool_result": {
      if (part.Name === "agent") return null;
      return (
        <ToolResultBlock
          name={part.Name}
          content={part.Content}
          isError={part.IsError}
          metadata={part.Metadata}
        />
      );
    }
    // Fork patch: render explicit error/empty finish parts so a failed turn is
    // never silently rendered as a blank block. See CHANGELOG.fork.md.
    case "finish": {
      // Stream stalled AFTER substantive work happened (tool calls, text,
      // reasoning) is not a real error — the model did useful things, the
      // provider just went quiet on the tail and the watchdog cut the stream.
      // Render that case as a soft amber "paused" notice so the user sees the
      // work above as legitimate, not framed inside a scary red failure block.
      //
      // CROSS-LANGUAGE SYNC: this "Stream stalled" literal mirrors
      // Go-side `streamStalledFinishTitle` in
      // internal/agent/coordinator.go — the single source of truth
      // that agent.Run writes and the retry logic matches against.
      // TypeScript can't import the Go constant, so the two are kept
      // in sync by comment cross-reference, not via the WS/JSON
      // protocol. If the Go literal ever changes, update it here too,
      // or this paused-block branch silently stops matching and a
      // stalled turn renders as a red FinishErrorBlock instead.
      if (part.Reason === "error" && part.Message === "Stream stalled" && partialWorkDone) {
        return <StreamPausedBlock details={part.Details} />;
      }
      const asked = parseAwaitingAnswer(part.Reason, part.Message, part.Details);
      if (asked) {
        return <AskQuestionBlock question={asked.question} options={asked.options} sessionID={sessionID ?? ""} />;
      }
      if (part.Reason === "error" || part.Reason === "canceled") {
        return <FinishErrorBlock reason={part.Reason} message={part.Message} details={part.Details} />;
      }
      return null;
    }
    default: return null;
  }
});
