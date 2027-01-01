# Copyright 2024 The Aibrix Team.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# 	http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

from __future__ import annotations

from typing import TYPE_CHECKING, Optional

from fastapi import APIRouter, HTTPException, Request
from pydantic import BaseModel, Field, field_validator

from aibrix.logger import init_logger

if TYPE_CHECKING:
    from aibrix.metadata.store import MetadataStore

logger = init_logger(__name__)
router = APIRouter()


class User(BaseModel):
    """User model with rate limiting configuration.

    Matches Go implementation:
    - Name: Required, user identifier
    - RPM: Legacy field retained for compatibility and ignored by the gateway
    - TPM: Tokens per minute limit
    """

    name: str = Field(..., description="User name (required)")
    rpm: int = Field(
        default=0,
        description=(
            "Legacy value ignored by the gateway. For a request limit shared "
            "by all users, set requestsPerSecond on the model profile."
        ),
        json_schema_extra={"deprecated": True},
    )
    tpm: int = Field(
        default=0,
        description="Tokens per minute limit. Zero selects the gateway default of 100,000.",
    )

    @field_validator("rpm", "tpm")
    @classmethod
    def validate_non_negative(cls, v: int) -> int:
        """Validate that rpm and tpm are non-negative."""
        if v < 0:
            raise ValueError("rpm and tpm must be non-negative")
        return v


class UserResponse(BaseModel):
    """Response model for user operations."""

    message: str
    user: Optional[User] = None


def _gen_key(name: str) -> str:
    """Generate storage key for user.

    Args:
        name: User name

    Returns:
        Storage key in format: aibrix-users/{name}
    """
    return f"aibrix-users/{name}"


def _get_metadata_store(request: Request) -> MetadataStore:
    """Get metadata store from app state.

    Args:
        request: FastAPI request object

    Returns:
        MetadataStore instance
    """
    return request.app.state.metadata_store


@router.post("/CreateUser")
async def create_user(request: Request, user: User) -> UserResponse:
    """Create a new user with rate limits.

    If user already exists, returns existing user without modification.

    Args:
        request: FastAPI request
        user: User data to create

    Returns:
        UserResponse with creation status
    """
    store = _get_metadata_store(request)
    key = _gen_key(user.name)

    # Check if user exists
    data = await store.get(key)
    if data is not None:
        logger.info(f"User already exists: {user.name}")
        return UserResponse(
            message=f"User: {user.name} exists", user=User.model_validate_json(data)
        )

    # Store user as JSON
    await store.set(key, user.model_dump_json())

    logger.info(f"Created user: {user.name}, tpm={user.tpm}")
    return UserResponse(message=f"Created User: {user.name}", user=user)


@router.post("/ReadUser")
async def read_user(request: Request, user: User) -> UserResponse:
    """Read user information.

    Args:
        request: FastAPI request
        user: User with name to look up

    Returns:
        UserResponse with user data

    Raises:
        HTTPException: 404 if user not found
    """
    store = _get_metadata_store(request)
    key = _gen_key(user.name)

    data = await store.get(key)
    if not data:
        logger.warning(f"User not found: {user.name}")
        raise HTTPException(status_code=404, detail="user does not exist")

    # Parse JSON data
    stored_user = User.model_validate_json(data)

    logger.info(f"Read user: {stored_user.name}")
    return UserResponse(message=f"User: {stored_user.name}", user=stored_user)


@router.post("/UpdateUser")
async def update_user(request: Request, user: User) -> UserResponse:
    """Update user information.

    Args:
        request: FastAPI request
        user: Updated user data

    Returns:
        UserResponse with update status

    Raises:
        HTTPException: 404 if user not found
    """
    store = _get_metadata_store(request)
    key = _gen_key(user.name)

    # Check if user exists
    if not await store.exists(key):
        logger.warning(f"Cannot update non-existent user: {user.name}")
        raise HTTPException(status_code=404, detail=f"User: {user.name} does not exist")

    # Update user
    await store.set(key, user.model_dump_json())

    logger.info(f"Updated user: {user.name}, tpm={user.tpm}")
    return UserResponse(message=f"Updated User: {user.name}", user=user)


@router.post("/DeleteUser")
async def delete_user(request: Request, user: User) -> UserResponse:
    """Delete a user.

    Args:
        request: FastAPI request
        user: User with name to delete

    Returns:
        UserResponse with deletion status

    Raises:
        HTTPException: 404 if user not found
    """
    store = _get_metadata_store(request)
    key = _gen_key(user.name)

    # Check if user exists
    if not await store.exists(key):
        logger.warning(f"Cannot delete non-existent user: {user.name}")
        raise HTTPException(status_code=404, detail=f"User: {user.name} does not exist")

    # Delete user
    await store.delete(key)

    logger.info(f"Deleted user: {user.name}")
    return UserResponse(message=f"Deleted User: {user.name}", user=user)
