add_subdirectory(nlohmann)
add_subdirectory(sheredom)

if (LLAMA_BUILD_COMMON)
    add_subdirectory(cpp-httplib)
endif()
