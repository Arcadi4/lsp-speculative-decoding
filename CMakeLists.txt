cmake_minimum_required(VERSION 3.19)
project(lsp-speculative-decoding LANGUAGES C CXX)

if(NOT EXISTS "${CMAKE_CURRENT_SOURCE_DIR}/llama.cpp/CMakeLists.txt")
    message(FATAL_ERROR "Missing llama.cpp. Run git submodule update --init llama.cpp")
endif()

set(CMAKE_RUNTIME_OUTPUT_DIRECTORY "${CMAKE_BINARY_DIR}/bin")
set(CMAKE_LIBRARY_OUTPUT_DIRECTORY "${CMAKE_BINARY_DIR}/bin")
set(LLAMA_BUILD_COMMON ON)
set(LLAMA_BUILD_EXAMPLES OFF)
set(LLAMA_BUILD_TESTS OFF)
set(LLAMA_BUILD_TOOLS OFF)
set(LLAMA_BUILD_APP OFF)
add_subdirectory(llama.cpp EXCLUDE_FROM_ALL)

# All common translation units must see the same extended common_params layout.
# Quoted includes search the source directory first, so overlay the whole target.
find_program(PATCH_EXECUTABLE patch REQUIRED)
set(upstream "${CMAKE_CURRENT_SOURCE_DIR}/llama.cpp/common")
set(overlay "${CMAKE_CURRENT_BINARY_DIR}/common")
set(adapter "${CMAKE_CURRENT_SOURCE_DIR}/decoder/llama-common.patch")
set_property(DIRECTORY APPEND PROPERTY CMAKE_CONFIGURE_DEPENDS "${adapter}")
set(patched common.h arg.cpp speculative.cpp)
foreach(file IN LISTS patched)
    configure_file("${upstream}/${file}" "patch-input/${file}" COPYONLY)
endforeach()
execute_process(COMMAND "${PATCH_EXECUTABLE}" -p1 -f -F 0 -i "${adapter}"
                WORKING_DIRECTORY "${CMAKE_CURRENT_BINARY_DIR}/patch-input"
                COMMAND_ERROR_IS_FATAL ANY)

get_target_property(sources llama-common SOURCES)
list(FILTER sources INCLUDE REGEX "\\.cpp$")
file(GLOB_RECURSE headers "${upstream}/*.h" "${upstream}/*.hpp")
set(overlay_sources)
foreach(source IN LISTS sources headers)
    get_filename_component(path "${source}" ABSOLUTE BASE_DIR "${upstream}")
    file(RELATIVE_PATH file "${upstream}" "${path}")
    if(file IN_LIST patched)
        set(path "${CMAKE_CURRENT_BINARY_DIR}/patch-input/${file}")
    endif()
    configure_file("${path}" "${overlay}/${file}" COPYONLY)
    list(APPEND overlay_sources "${overlay}/${file}")
endforeach()
set_property(TARGET llama-common PROPERTY SOURCES "${overlay_sources}")
target_include_directories(llama-common BEFORE PUBLIC "${overlay}" "${CMAKE_CURRENT_SOURCE_DIR}/decoder")

add_executable(llama-speculative-simple decoder/speculative-simple.cpp)
target_link_libraries(llama-speculative-simple PRIVATE llama-common)

find_program(GO_EXECUTABLE go REQUIRED)
add_custom_target(lsp-draft ALL
    COMMAND "${GO_EXECUTABLE}" build -o "${CMAKE_RUNTIME_OUTPUT_DIRECTORY}/lsp-draft" .
    WORKING_DIRECTORY "${CMAKE_CURRENT_SOURCE_DIR}/lsp-draft"
    VERBATIM)

include(CTest)
if(BUILD_TESTING)
    add_executable(test-lsp-index tests/test-lsp-index.cpp)
    target_link_libraries(test-lsp-index PRIVATE llama-common)
    add_test(NAME test-lsp-index COMMAND test-lsp-index)
endif()
