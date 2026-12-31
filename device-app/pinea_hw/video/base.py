"""Base types and interface for PineaCAM video sources."""

from __future__ import annotations

from abc import ABC, abstractmethod
from dataclasses import dataclass
from typing import Optional


@dataclass(frozen=True)
class VideoFrame:
    """Single captured JPEG frame."""

    jpeg: bytes
    width: int
    height: int
    timestamp: float
    source: str
    connection_epoch: int = 0
    baseline_complete: bool = True
    display_role: str = ""
    source_generation: int = 0


class VideoSource(ABC):
    """Abstract video source producing JPEG frames."""

    name: str = "base"

    @abstractmethod
    def is_available(self) -> bool:
        """Return True if this video source can be opened on the current host."""

    @abstractmethod
    def open(self) -> None:
        """Acquire underlying capture resources."""

    @abstractmethod
    def close(self) -> None:
        """Release underlying capture resources."""

    @abstractmethod
    def read_frame(self) -> Optional[VideoFrame]:
        """Capture and return a single JPEG VideoFrame, or None when no frame is ready."""
