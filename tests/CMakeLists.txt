find_package(Threads REQUIRED)

llama_add_compile_flags()

add_executable(test-lsp-index test-lsp-index.cpp)
target_compile_features(test-lsp-index PRIVATE cxx_std_17)
target_link_libraries(test-lsp-index PRIVATE llama-common)

add_test(
    NAME test-lsp-index
    WORKING_DIRECTORY ${CMAKE_CURRENT_BINARY_DIR}
    COMMAND $<TARGET_FILE:test-lsp-index>)

set_property(TEST test-lsp-index PROPERTY LABELS behavior)
