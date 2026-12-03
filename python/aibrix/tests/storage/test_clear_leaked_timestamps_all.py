# Copyright 2024 The Aibrix Team.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

from types import SimpleNamespace

from aibrix.scripts.clear_leaked_timestamps_all import (
    build_finalized_job_cleanup_plan,
    classify_timestamps_all_member,
)


def test_classify_timestamps_all_member_keeps_existing_payload() -> None:
    assert classify_timestamps_all_member("batchjob/job-1", payload_exists=True) is None


def test_classify_timestamps_all_member_flags_missing_payload() -> None:
    assert (
        classify_timestamps_all_member("batchjob/job-1", payload_exists=False)
        == "missing_payload"
    )


def test_classify_timestamps_all_member_flags_internal_indexes() -> None:
    assert (
        classify_timestamps_all_member("timestamps:batchjob", payload_exists=True)
        == "internal_timestamp_index"
    )
    assert (
        classify_timestamps_all_member("batchjob:index", payload_exists=True)
        == "internal_parent_index"
    )
    assert (
        classify_timestamps_all_member("storage:version", payload_exists=True)
        == "internal_storage_version"
    )


def test_build_finalized_job_cleanup_plan_for_finalized_job() -> None:
    job = SimpleNamespace(
        job_id="job-1",
        finished=True,
        status=SimpleNamespace(
            temp_output_file_id="upload-output",
            temp_error_file_id="upload-error",
        ),
    )

    plan = build_finalized_job_cleanup_plan(job)

    assert plan is not None
    assert plan.status_copy_prefix == "batchstatus_copies:job-1/"
    assert plan.done_prefix == "batch:job-1:done/"
    assert plan.multipart_prefixes == (
        ".multipart/upload-output/",
        ".multipart/upload-error/",
    )


def test_build_finalized_job_cleanup_plan_skips_unfinished_jobs() -> None:
    job = SimpleNamespace(
        job_id="job-1",
        finished=False,
        status=SimpleNamespace(
            temp_output_file_id="upload-output",
            temp_error_file_id="upload-error",
        ),
    )

    assert build_finalized_job_cleanup_plan(job) is None
